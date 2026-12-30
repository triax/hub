package recruitreminder

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/api/sheets/v4"
)

const claimKey = "triax.rem.v1"

var errClaim = errors.New("cannot confirm reminder reservation")

// Claim reserves a whole run, including all thread replies, before sending.
// Only a confirmed create grants permission. A crash after reservation can
// omit notices, but re-running the cron job won't send the same batch twice.
func Claim(ctx context.Context, svc *sheets.Service, book string, day time.Time, k Kind) (bool, error) {
	want := claimMarker(day, k)
	if svc == nil || book == "" || want == nil {
		return false, errClaim
	}
	var reqs []*sheets.Request
	if k == Summary {
		var err error
		reqs, err = expiredClaims(ctx, svc, book, day)
		if err != nil {
			return false, errClaim
		}
	}
	// Sheets enforces MetadataId uniqueness per workbook. Don't race via
	// a separate "is it free?" read. Cleanup and creation share one batch.
	reqs = append(reqs, &sheets.Request{CreateDeveloperMetadata: &sheets.CreateDeveloperMetadataRequest{DeveloperMetadata: want}})
	resp, err := svc.Spreadsheets.BatchUpdate(book, &sheets.BatchUpdateSpreadsheetRequest{Requests: reqs}).Context(ctx).Do()
	if err == nil && resp != nil && resp.SpreadsheetId == book && len(resp.Replies) == len(reqs) {
		r := resp.Replies[len(reqs)-1]
		if r != nil && r.CreateDeveloperMetadata != nil && sameClaim(r.CreateDeveloperMetadata.DeveloperMetadata, want) {
			return true, nil
		}
	}

	// A timeout after a committed write is indistinguishable from another
	// worker winning. Never issue a second write or treat a collision as ours.
	got, err := svc.Spreadsheets.DeveloperMetadata.Get(book, want.MetadataId).Context(ctx).Do()
	if err == nil && sameClaim(got, want) {
		return false, nil
	}
	return false, errClaim
}

func claimMarker(day time.Time, k Kind) *sheets.DeveloperMetadata {
	// Job suffixes are stable: add new types at the end, never reorder.
	slot := slices.Index([]Kind{Week, Meal, Eve, Follow, Summary}, k)
	y, m, d := day.In(JST).Date()
	if slot < 0 || y < 1900 || y > 9999 {
		return nil
	}
	return &sheets.DeveloperMetadata{
		MetadataId:    1_000_000_000 + int64((y*10000+int(m)*100+d)*10+slot+1),
		MetadataKey:   claimKey,
		MetadataValue: day.In(JST).Format("20060102") + ":" + string(k),
		Location:      &sheets.DeveloperMetadataLocation{Spreadsheet: true},
		Visibility:    "DOCUMENT",
	}
}

func sameClaim(got, want *sheets.DeveloperMetadata) bool {
	return got != nil && want != nil && got.MetadataId == want.MetadataId &&
		got.MetadataKey == want.MetadataKey && got.MetadataValue == want.MetadataValue &&
		got.Visibility == want.Visibility && got.Location != nil && got.Location.Spreadsheet &&
		(got.Location.LocationType == "" || got.Location.LocationType == "SPREADSHEET")
}

func claimFilter() *sheets.DeveloperMetadataLookup {
	return &sheets.DeveloperMetadataLookup{
		MetadataKey: claimKey, Visibility: "DOCUMENT",
		MetadataLocation: &sheets.DeveloperMetadataLocation{Spreadsheet: true}, LocationMatchingStrategy: "EXACT_LOCATION",
	}
}

// Trim only our own document-level markers once per weekly summary. With
// 90 days retained, even five runs per day fit well below 30,000 characters.
func expiredClaims(ctx context.Context, svc *sheets.Service, book string, day time.Time) ([]*sheets.Request, error) {
	found, err := svc.Spreadsheets.DeveloperMetadata.Search(book, &sheets.SearchDeveloperMetadataRequest{
		DataFilters: []*sheets.DataFilter{{DeveloperMetadataLookup: claimFilter()}},
	}).Fields("matchedDeveloperMetadata(developerMetadata)").Context(ctx).Do()
	if err != nil || found == nil {
		return nil, errClaim
	}
	y, m, d := day.In(JST).Date()
	cutoff := time.Date(y, m, d, 0, 0, 0, 0, JST).AddDate(0, 0, -90)
	var requests []*sheets.Request
	for _, match := range found.MatchedDeveloperMetadata {
		if match == nil || match.DeveloperMetadata == nil {
			continue
		}
		item := match.DeveloperMetadata
		date, kind, ok := strings.Cut(item.MetadataValue, ":")
		at, err := time.ParseInLocation("20060102", date, JST)
		if !ok || err != nil || !at.Before(cutoff) || !sameClaim(item, claimMarker(at, Kind(kind))) {
			continue
		}
		// Also match the exact key, date, job and location at deletion time.
		filter := claimFilter()
		filter.MetadataId, filter.MetadataValue = item.MetadataId, item.MetadataValue
		requests = append(requests, &sheets.Request{DeleteDeveloperMetadata: &sheets.DeleteDeveloperMetadataRequest{
			DataFilter: &sheets.DataFilter{DeveloperMetadataLookup: filter},
		}})
	}
	return requests, nil
}
