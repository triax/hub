package instagramdm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/api/option"
	"google.golang.org/api/secretmanager/v1"
	"google.golang.org/api/storage/v1"
)

type storeTransport func(*http.Request) (*http.Response, error)

func (rt storeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func makeMockStore(t *testing.T, rt storeTransport) *cloudStore {
	t.Helper()
	client := option.WithHTTPClient(&http.Client{Transport: rt})
	gcs, err := storage.NewService(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	sm, err := secretmanager.NewService(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	return &cloudStore{storage: gcs, secrets: sm, bucket: "example-dm-state", project: "example-only"}
}

func mockStoreResponse(code int, text string) *http.Response {
	return &http.Response{Header: make(http.Header), StatusCode: code,
		Body: io.NopCloser(strings.NewReader(text)), ContentLength: -1}
}

func TestTokenFromLatestSecretOnly(t *testing.T) {
	const dummy = "unit-test-placeholder"
	encoded := base64.StdEncoding.EncodeToString([]byte(dummy))
	sum := crc32.Checksum([]byte(dummy), crc32.MakeTable(crc32.Castagnoli))
	payload := fmt.Sprintf(`{"payload":{"data":%q,"dataCrc32c":"%d"}}`, encoded, sum)
	for _, tc := range []struct {
		name string
		code int
		data string
		ok   bool
	}{
		{"ok", 200, payload, true},
		{"missing", 200, `{}`, false},
		{"bad encoding", 200, `{"payload":{"data":"!"}}`, false},
		{"checksum", 200, fmt.Sprintf(`{"payload":{"data":%q,"dataCrc32c":"%d"}}`, encoded, sum+1), false},
		{"bad character", 200, `{"payload":{"data":"YQo="}}`, false},
		{"empty", 200, `{"payload":{}}`, false},
		{"denied", 403, `{"error":{"message":"private"}}`, false},
		{"absent", 404, `{"error":{"message":"private"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := makeMockStore(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.Host != "secretmanager.googleapis.com" ||
					r.URL.Path != "/v1/projects/example-only/secrets/instagram-dm-token/versions/latest:access" {
					t.Fatal("unexpected secret request")
				}
				return mockStoreResponse(tc.code, tc.data), nil
			})
			token, err := s.Token(t.Context())
			if tc.ok {
				if err != nil || token != dummy {
					t.Fatal("credential not decoded")
				}
			} else if !errors.Is(err, errDMToken) || token != "" {
				t.Fatal("unexpected credential error handling")
			}
		})
	}
}

func TestLoadGenerations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		headers []string
		body    string
		gen     int64
		fail    bool
	}{
		{"snapshot", 200, []string{"124"}, "{}", 124, false},
		{"missing", 404, nil, "private", 0, false},
		{"forbidden", 403, nil, "private", 0, true},
		{"unavailable", 503, nil, "private", 0, true},
		{"partial", 206, []string{"124"}, "{}", 0, true},
		{"ambiguous", 200, []string{"1", "2"}, "{}", 0, true},
		{"absent generation", 200, nil, "{}", 0, true},
		{"zero generation", 200, []string{"0"}, "{}", 0, true},
		{"oversize stream", 200, []string{"23"}, strings.Repeat("x", stateByteLimit+1), 0, true},
		{"empty object", 200, []string{"23"}, "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := makeMockStore(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodGet || r.URL.Path != "/storage/v1/b/example-dm-state/o/state-v1.json" ||
					r.URL.Query().Get("alt") != "media" {
					t.Fatal("unexpected state request")
				}
				response := mockStoreResponse(tc.code, tc.body)
				for _, h := range tc.headers {
					response.Header.Add("X-Goog-Generation", h)
				}
				return response, nil
			})
			raw, generation, err := s.Load(t.Context())
			if calls != 1 || (err != nil) != tc.fail || generation != tc.gen {
				t.Fatalf("load calls=%d generation=%d err=%v", calls, generation, err)
			}
			if generation == 0 && raw != nil || generation != 0 && string(raw) != tc.body {
				t.Fatal("state mismatch")
			}
			if err != nil && err != errCloudStore {
				t.Fatal("unredacted error")
			}
		})
	}
}

func TestSavePreconditions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		gen    int64
		code   int
		result string
		want   int64
	}{
		{"create only", 0, 200, `{"generation":"23"}`, 23},
		{"replace only", 23, 200, `{"generation":"35"}`, 35},
		{"concurrent create", 0, 412, "private", 0},
		{"stale version", 23, 412, "private", 0},
		{"no generation", 23, 200, `{}`, 0},
		{"old generation", 23, 200, `{"generation":"23"}`, 0},
		{"unavailable", 0, 500, "private", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const raw = `{"schema":1}`
			calls := 0
			s := makeMockStore(t, func(r *http.Request) (*http.Response, error) {
				calls++
				q := r.URL.Query()
				if r.Method != http.MethodPost || r.URL.Path != "/upload/storage/v1/b/example-dm-state/o" ||
					q.Get("ifGenerationMatch") != fmt.Sprint(tc.gen) || q.Get("uploadType") != "multipart" {
					t.Fatal("wrong target or missing generation guard")
				}
				_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if err != nil {
					t.Fatal("invalid upload")
				}
				reader := multipart.NewReader(r.Body, params["boundary"])
				meta, err := reader.NextPart()
				var obj storage.Object
				if err != nil || json.NewDecoder(meta).Decode(&obj) != nil || obj.Name != "state-v1.json" ||
					obj.CacheControl != "no-store" || obj.ContentType != "application/json" {
					t.Fatal("wrong object metadata")
				}
				body, err := reader.NextPart()
				if err != nil {
					t.Fatal("missing data")
				}
				content, err := io.ReadAll(body)
				if err != nil || string(content) != raw {
					t.Fatal("wrong upload body")
				}
				return mockStoreResponse(tc.code, tc.result), nil
			})
			gen, err := s.Save(t.Context(), []byte(raw), tc.gen)
			if calls != 1 || gen != tc.want || (err == nil) != (tc.want > 0) || err != nil && err != errCloudStore {
				t.Fatalf("save calls=%d generation=%d err=%v", calls, gen, err)
			}
		})
	}
}

func TestStoreRejectsInvalidRequests(t *testing.T) {
	for _, pair := range [][2]string{{"../wrong", "example-only"}, {"example-only", "../other"}} {
		if s, err := newCloudStore(t.Context(), pair[0], pair[1], false); err == nil || s != nil {
			t.Fatal("invalid destination")
		}
	}
	s := makeMockStore(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected request")
		return nil, nil
	})
	for _, data := range [][]byte{nil, make([]byte, stateByteLimit+1)} {
		if gen, err := s.Save(context.Background(), data, 0); err == nil || gen != 0 {
			t.Fatal("invalid length")
		}
	}
	if gen, err := s.Save(t.Context(), []byte("{}"), -1); err == nil || gen != 0 {
		t.Fatal("invalid generation")
	}
}

func TestDevTokenIsolation(t *testing.T) {
	called := false
	s := makeMockStore(t, func(r *http.Request) (*http.Response, error) {
		called = true
		if r.URL.Path != "/v1/projects/example-only/secrets/instagram-dm-token-dev/versions/latest:access" {
			t.Fatal("DEVの取得先が不正")
		}
		return nil, errors.New("検証用")
	})
	s.dev = true
	if _, err := s.Token(t.Context()); !called || err == nil {
		t.Fatal("本番への代替取得は禁止")
	}
}
