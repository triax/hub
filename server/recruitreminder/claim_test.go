package recruitreminder

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

type claimTransport func(*http.Request) (int, any)

func (fn claimTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	code, data := fn(req)
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func claimService(t *testing.T, fn claimTransport) *sheets.Service {
	t.Helper()
	svc, err := sheets.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: fn}))
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func claimCreated(m *sheets.DeveloperMetadata, count int) *sheets.BatchUpdateSpreadsheetResponse {
	replies := make([]*sheets.Response, count)
	replies[count-1] = &sheets.Response{CreateDeveloperMetadata: &sheets.CreateDeveloperMetadataResponse{DeveloperMetadata: m}}
	return &sheets.BatchUpdateSpreadsheetResponse{SpreadsheetId: "book", Replies: replies}
}

func TestClaimSlots(t *testing.T) {
	utc := time.Date(2027, 1, 3, 15, 0, 0, 0, time.UTC)
	for i, k := range []Kind{Week, Meal, Eve, Follow, Summary} {
		m := claimMarker(utc, k)
		if m.MetadataId != 1202701041+int64(i) || m.MetadataValue != "20270104:"+string(k) ||
			m.MetadataKey != claimKey || !m.Location.Spreadsheet || m.Visibility != "DOCUMENT" ||
			claimMarker(utc.Add(-time.Second), k).MetadataId == m.MetadataId {
			t.Fatalf("bad marker for %s", k)
		}
	}
	if claimMarker(time.Time{}, Week) != nil || claimMarker(utc, "other") != nil {
		t.Fatal("invalid slot accepted")
	}
}

func TestClaimConcurrent(t *testing.T) {
	d := time.Date(2027, 1, 4, 12, 0, 0, 0, JST)
	want := claimMarker(d, Meal)
	var created atomic.Bool
	svc := claimService(t, func(r *http.Request) (int, any) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/book/developerMetadata/"+strconv.FormatInt(want.MetadataId, 10)):
			return 200, want
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/book:batchUpdate"):
			var batch sheets.BatchUpdateSpreadsheetRequest
			if json.NewDecoder(r.Body).Decode(&batch) != nil || len(batch.Requests) != 1 ||
				batch.Requests[0].CreateDeveloperMetadata == nil ||
				!sameClaim(batch.Requests[0].CreateDeveloperMetadata.DeveloperMetadata, want) {
				t.Error("expected only one metadata create")
				return 400, nil
			}
			if created.CompareAndSwap(false, true) {
				return 200, claimCreated(want, 1)
			}
			return 400, "already exists"
		default:
			t.Error("unexpected operation")
			return 400, nil
		}
	})
	results := make(chan bool, 8)
	for i := 0; i < cap(results); i++ {
		go func() {
			ok, err := Claim(context.Background(), svc, "book", d, Meal)
			if err != nil {
				t.Error(err)
			}
			results <- ok
		}()
	}
	winners := 0
	for i := 0; i < cap(results); i++ {
		if <-results {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("got %d winners", winners)
	}
}

func TestClaimUnknownOutcomeAndCollision(t *testing.T) {
	d := time.Date(2027, 1, 4, 0, 0, 0, 0, JST)
	for _, tc := range []struct {
		label   string
		change  func(*sheets.DeveloperMetadata)
		status  int
		wantErr bool
	}{
		{"lost acknowledgement", nil, 200, false},
		{"wrong owner", func(m *sheets.DeveloperMetadata) { m.MetadataKey = "someone-else" }, 200, true},
		{"wrong date", func(m *sheets.DeveloperMetadata) { m.MetadataValue = "20270105:eve" }, 200, true},
		{"different scope", func(m *sheets.DeveloperMetadata) { m.Visibility = "PROJECT" }, 200, true},
		{"sheet scope", func(m *sheets.DeveloperMetadata) { m.Location = &sheets.DeveloperMetadataLocation{SheetId: 17} }, 200, true},
		{"no record", nil, 404, true},
		{"no read access", nil, 403, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			reads, writes := 0, 0
			svc := claimService(t, func(r *http.Request) (int, any) {
				if r.Method == "POST" {
					writes++
					return 200, map[string]string{"spreadsheetId": "book"}
				}
				reads++
				m := claimMarker(d, Eve)
				if tc.change != nil {
					tc.change(m)
				}
				return tc.status, m
			})
			ok, err := Claim(context.Background(), svc, "book", d, Eve)
			if ok || (err != nil) != tc.wantErr || err != nil && err != errClaim || writes != 1 || reads != 1 {
				t.Fatalf("unsafe or unredacted result: sent=%v err=%v requests=%d/%d", ok, err, writes, reads)
			}
		})
	}
}

func TestClaimSummaryExpiresOnlyOwnOldMetadata(t *testing.T) {
	d := time.Date(2027, 1, 4, 18, 0, 0, 0, JST)
	old := claimMarker(d.AddDate(0, 0, -91), Meal)
	other := claimMarker(d.AddDate(0, 0, -100), Week)
	other.MetadataKey = "other"
	foreignID := claimMarker(d.AddDate(0, 0, -100), Summary)
	foreignID.MetadataId++
	svc := claimService(t, func(r *http.Request) (int, any) {
		if strings.HasSuffix(r.URL.Path, "/developerMetadata:search") {
			items := []*sheets.DeveloperMetadata{old, other, foreignID, claimMarker(d.AddDate(0, 0, -90), Meal), claimMarker(d, Follow)}
			resp := &sheets.SearchDeveloperMetadataResponse{}
			for _, item := range items {
				resp.MatchedDeveloperMetadata = append(resp.MatchedDeveloperMetadata, &sheets.MatchedDeveloperMetadata{DeveloperMetadata: item})
			}
			return 200, resp
		}
		var req sheets.BatchUpdateSpreadsheetRequest
		if !strings.HasSuffix(r.URL.Path, "/book:batchUpdate") || json.NewDecoder(r.Body).Decode(&req) != nil ||
			len(req.Requests) != 2 || req.Requests[0].DeleteDeveloperMetadata == nil || req.Requests[1].CreateDeveloperMetadata == nil {
			t.Fatal("expected one deletion plus one create")
		}
		f := req.Requests[0].DeleteDeveloperMetadata.DataFilter.DeveloperMetadataLookup
		if f.MetadataId != old.MetadataId || f.MetadataKey != claimKey || f.MetadataValue != old.MetadataValue ||
			f.Visibility != "DOCUMENT" || !f.MetadataLocation.Spreadsheet || f.LocationMatchingStrategy != "EXACT_LOCATION" {
			t.Fatal("unsafe cleanup filter")
		}
		return 200, claimCreated(claimMarker(d, Summary), 2)
	})
	if ok, err := Claim(context.Background(), svc, "book", d, Summary); !ok || err != nil {
		t.Fatalf("summary not reserved %t %v", ok, err)
	}
}
