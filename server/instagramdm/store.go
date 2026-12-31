package instagramdm

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/secretmanager/v1"
	"google.golang.org/api/storage/v1"
)

const (
	stateObjectName = "state-v1.json"
	stateByteLimit  = 2 << 20
)

var (
	errCloudStore    = errors.New("instagram notification state unavailable")
	errDMToken       = errors.New("instagram credential unavailable")
	errUnprovisioned = fmt.Errorf("%w: not provisioned", errDMToken)
	dmCredential     = regexp.MustCompile(`^[a-zA-Z0-9._~+/=-]+$`)
)

type cloudStore struct {
	storage *storage.Service
	secrets *secretmanager.Service
	bucket  string
	project string
}

func newCloudStore(ctx context.Context, project, bucket string) (*cloudStore, error) {
	if !regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`).MatchString(project) ||
		!regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`).MatchString(bucket) {
		return nil, errCloudStore
	}
	// ADC は専用サービスアカウント。SDK のデバッグ出力にも応答本文を残さない。
	quiet := option.WithLogger(slog.New(slog.DiscardHandler))
	gcs, err := storage.NewService(ctx, quiet, option.WithScopes(storage.DevstorageReadWriteScope))
	if err != nil {
		return nil, errCloudStore
	}
	sm, err := secretmanager.NewService(ctx, quiet, option.WithScopes(secretmanager.CloudPlatformScope))
	if err != nil {
		return nil, errDMToken
	}
	return &cloudStore{
		storage: gcs,
		secrets: sm,
		bucket:  bucket,
		project: project,
	}, nil
}

func (s *cloudStore) Token(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	version := "projects/" + s.project + "/secrets/instagram-dm-token/versions/latest"
	res, err := s.secrets.Projects.Secrets.Versions.Access(version).Context(ctx).Do()
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && (apiErr.Code == http.StatusForbidden || apiErr.Code == http.StatusNotFound) {
		return "", errUnprovisioned
	}
	if err != nil || res == nil || res.Payload == nil {
		return "", errDMToken
	}
	data, err := base64.StdEncoding.Strict().DecodeString(res.Payload.Data)
	if err != nil || len(data) == 0 || len(data) > 6000 {
		return "", errDMToken
	}
	if sum := res.Payload.DataCrc32c; sum != 0 && sum != int64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))) {
		return "", errDMToken
	}
	if !dmCredential.Match(data) {
		return "", errDMToken
	}
	return string(data), nil
}

func (s *cloudStore) Load(ctx context.Context) ([]byte, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// 本文と世代番号を同じ応答から取得し、別の処理が途中で上書きしても混同しない。
	res, err := s.storage.Objects.Get(s.bucket, stateObjectName).Context(ctx).Download()
	if err != nil {
		var apiErr *googleapi.Error
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound {
			return nil, 0, nil
		}
		return nil, 0, errCloudStore
	}
	defer res.Body.Close()
	values := res.Header.Values("X-Goog-Generation")
	if res.StatusCode != http.StatusOK || len(values) != 1 || res.ContentLength > stateByteLimit {
		return nil, 0, errCloudStore
	}
	gen, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil || gen <= 0 || strconv.FormatInt(gen, 10) != values[0] {
		return nil, 0, errCloudStore
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, stateByteLimit+1))
	if err != nil || len(raw) == 0 || len(raw) > stateByteLimit {
		return nil, 0, errCloudStore
	}
	return raw, gen, nil
}

func (s *cloudStore) Save(ctx context.Context, raw []byte, generation int64) (int64, error) {
	if generation < 0 || len(raw) == 0 || len(raw) > stateByteLimit {
		return 0, errCloudStore
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// 0 は新規作成のみ。競合や結果不明時に無条件で再送しない。
	obj := &storage.Object{Name: stateObjectName, ContentType: "application/json", CacheControl: "no-store"}
	res, err := s.storage.Objects.Insert(s.bucket, obj).IfGenerationMatch(generation).
		Media(bytes.NewReader(raw), googleapi.ContentType("application/json"), googleapi.ChunkSize(0)).
		Fields("generation").Context(ctx).Do()
	if err != nil || res == nil || res.Generation <= 0 || res.Generation == generation {
		return 0, errCloudStore
	}
	return res.Generation, nil
}
