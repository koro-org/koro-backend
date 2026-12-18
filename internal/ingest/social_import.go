package ingest

import (
	"context"
	"encoding/csv"
	"errors"
	"io"
	"strings"
	"uuid"

	"koro/internal/authz"
	"koro/internal/platform/problem"
)

// adminImportSocialSources (BE-223; R-006 §4.4 discovery path 4): the
// research's club CSV of one university (output/ingest-demo/v2/*-kulupler.csv)
// read as it is. A header row names the columns: the club (kulup_adi or
// club_name; club_id optional) and the platforms (instagram, x_twitter or x
// or twitter, facebook, linkedin, tiktok, linktree); every other column (the
// university's name, notes, dates) is ignored. Each non-empty platform cell
// is a row of adminBulkAddSocialSources: a cell may hold several accounts
// separated by ';', each its first word (a researcher's note after the link
// is dropped); a cell that opens with '(' is a note, not an account, and is
// reported skipped (bad_handle). The rows are the given university's.

// SocialImportInput is the body of adminImportSocialSources.
type SocialImportInput struct {
	UniversityID uuid.UUID
	CSV          string
}

// MaxSocialImportBytes bounds the CSV of one call.
const MaxSocialImportBytes = 1 << 20

// importColumns maps a CSV header (lower case) to the platform of its cells.
var importColumns = map[string]Platform{
	"instagram": PlatformInstagram, "x_twitter": PlatformX, "x": PlatformX, "twitter": PlatformX,
	"facebook": PlatformFacebook, "linkedin": PlatformLinkedIn, "tiktok": PlatformTikTok, "linktree": PlatformLinktree,
}

// AdminImportSocialSources implements Service.
func (s *service) AdminImportSocialSources(ctx context.Context, a authz.Actor, in SocialImportInput) (BulkSocialResult, error) {
	if err := authz.Can(ctx, a, authz.IngestSourceCreate, adminSurface); err != nil {
		return BulkSocialResult{}, err
	}
	if len(in.CSV) > MaxSocialImportBytes {
		return BulkSocialResult{}, problem.Field("body.csv", "must be at most 1 MiB")
	}
	items, err := importItems(in.UniversityID, in.CSV)
	if err != nil {
		return BulkSocialResult{}, err
	}
	return s.bulkAdd(ctx, a, items)
}

// importItems reads the CSV's rows (422 on body.csv: no header, no club or
// platform column, a malformed file, no account, more than 1000 accounts).
func importItems(uni uuid.UUID, text string) ([]BulkSocialItem, error) {
	r := csv.NewReader(strings.NewReader(strings.TrimPrefix(text, "\ufeff")))
	r.FieldsPerRecord, r.LazyQuotes, r.ReuseRecord = -1, true, false
	header, err := r.Read()
	if err != nil {
		return nil, problem.Field("body.csv", "must start with a header row")
	}
	name, id := -1, -1
	cols := map[int]Platform{}
	colNames := map[int]string{}
	for i, h := range header {
		h = strings.ToLower(strings.TrimSpace(h))
		switch h {
		case "kulup_adi", "club_name":
			name = i
		case "club_id":
			id = i
		}
		if p, ok := importColumns[h]; ok {
			cols[i], colNames[i] = p, h
		}
	}
	if (name < 0 && id < 0) || len(cols) == 0 {
		return nil, problem.Field("body.csv", "needs a club column (kulup_adi, club_name or club_id) and a platform column")
	}
	var items []BulkSocialItem
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, problem.Field("body.csv", "is not a readable CSV")
		}
		line, _ := r.FieldPos(0)
		base := BulkSocialItem{UniversityID: uni, ClubName: cell(rec, name), Line: line}
		if v := cell(rec, id); v != "" {
			if cid, err := uuid.Parse(v); err == nil {
				base.ClubID = &cid
			}
		}
		for i := range header {
			p, ok := cols[i]
			if !ok {
				continue
			}
			for part := range strings.SplitSeq(cell(rec, i), ";") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				it := base
				it.Platform, it.Column = p, colNames[i]
				if !strings.HasPrefix(part, "(") {
					it.Handle = strings.Fields(part)[0]
				}
				items = append(items, it)
			}
		}
	}
	switch {
	case len(items) == 0:
		return nil, problem.Field("body.csv", "names no account")
	case len(items) > MaxBulkSocialItems:
		return nil, problem.Field("body.csv", "names more than 1000 accounts: split the file")
	}
	return items, nil
}

// cell is a record's trimmed field i ("" when absent).
func cell(rec []string, i int) string {
	if i < 0 || i >= len(rec) {
		return ""
	}
	return strings.TrimSpace(rec[i])
}
