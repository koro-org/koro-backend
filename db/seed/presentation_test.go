package seed_test

import (
	"bytes"
	"image/png"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"koro/db/seed"
)

const quarantine = "koro-quarantine-test"

func asMaps(rs []seed.Row) []map[string]any {
	out := make([]map[string]any, len(rs))
	for i, r := range rs {
		out[i] = map[string]any{}
		for j, c := range r.Cols {
			out[i][c] = r.Vals[j]
		}
	}
	return out
}

func buildWith(t *testing.T, ref seed.Reference, at time.Time, bucket string, full bool) *seed.Plan {
	t.Helper()
	o := seed.Options{Now: at, Tickets: tickets(t), PasswordHash: "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA",
		QuarantineBucket: bucket}
	fn := seed.Build
	if !full {
		fn = seed.BuildWithoutPresentation
	}
	p, err := fn(ref, o)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestBuild_PresentationAppendsOnly (BE-283): the presentation rows come
// after every earlier row, which keeps its ID, values and order, so a
// database seeded before BE-283 only gains the new rows on the next run.
func TestBuild_PresentationAppendsOnly(t *testing.T) {
	t.Parallel()
	ref := reference()
	for _, bucket := range []string{"", quarantine} {
		base := buildWith(t, ref, now, bucket, false)
		full := buildWith(t, ref, now, bucket, true)
		if len(full.Rows) <= len(base.Rows) || !reflect.DeepEqual(full.Rows[:len(base.Rows)], base.Rows) {
			t.Fatalf("bucket %q: the rows before the presentation step changed", bucket)
		}
		if !reflect.DeepEqual(full.After, base.After) {
			t.Fatalf("bucket %q: the after statements changed", bucket)
		}
		added := map[string]int{}
		for _, r := range full.Rows[len(base.Rows):] {
			added[r.Table]++
		}
		want := map[string]int{"users": 1, "edu_verifications": 1, "student_profiles": 1, "event_staff": 1}
		if bucket != "" {
			want["users"] = 3 // the door worker and the two students with a pending document
		}
		if !reflect.DeepEqual(added, want) {
			t.Fatalf("bucket %q: presentation rows %v, want %v", bucket, added, want)
		}
		baseCounts, fullCounts := base.Counts(), full.Counts()
		if fullCounts["incoming_bank_transfers"] != 2 || baseCounts["incoming_bank_transfers"] != 0 {
			t.Fatalf("transfers planned: %d (base %d)", fullCounts["incoming_bank_transfers"], baseCounts["incoming_bank_transfers"])
		}
		docs := 0
		if bucket != "" {
			docs = 2
		}
		if fullCounts["files"] != docs || full.HasDocuments() != (docs > 0) {
			t.Fatalf("bucket %q: %d files planned", bucket, fullCounts["files"])
		}
		if fullCounts["edu_verifications"] != baseCounts["edu_verifications"]+1+docs {
			t.Fatalf("bucket %q: edu_verifications %d, base %d", bucket, fullCounts["edu_verifications"], baseCounts["edu_verifications"])
		}
	}
}

// TestBuild_PresentationScenarios (BE-283): the door worker scans tickets
// of an upcoming published talk of the main club, the transfers wait for
// a match (one carries the unpaid package order's code and exact amount),
// the pending documents are complete uploads waiting for their scan.
func TestBuild_PresentationScenarios(t *testing.T) {
	t.Parallel()
	ref := reference()
	p := buildWith(t, ref, now, quarantine, true)
	d := p.Demo.Presentation
	byID := func(table string, id uuid.UUID) map[string]any {
		t.Helper()
		for _, r := range rows(p, table) {
			if r["id"] == id {
				return r
			}
		}
		t.Fatalf("%s %s not planned", table, id)
		return nil
	}
	var door map[string]any
	for _, u := range rows(p, "users") {
		if u["email"] == seed.DoorEmail {
			door = u
		}
	}
	if door == nil || door["id"] != d.DoorUserID || door["password_hash"] == nil || door["signup_persona"] != "student" {
		t.Fatalf("door worker = %v", door)
	}
	e := byID("events", d.DoorEventID)
	starts, _ := e["starts_at"].(time.Time)
	if e["org_id"] != p.Demo.MainClubOrgID || e["status"] != "published" || e["checkin_enabled"] != true ||
		!starts.After(now) || !strings.HasPrefix(e["title"].(string), "Söyleşi: ") {
		t.Fatalf("door event = %v", e)
	}
	staff := rows(p, "event_staff")
	if len(staff) != 1 || staff[0]["user_id"] != d.DoorUserID || staff[0]["event_id"] != d.DoorEventID ||
		staff[0]["org_id"] != e["org_id"] || staff[0]["role"] != "scanner" {
		t.Fatalf("event_staff = %v", staff)
	}
	if !slices.ContainsFunc(p.Accounts, func(a seed.Account) bool { return a.Email == seed.DoorEmail && !a.NoPassword }) {
		t.Fatal("the door worker is not in the account list")
	}
	verified := 0
	for _, v := range rows(p, "edu_verifications") {
		if v["user_id"] == d.DoorUserID && v["status"] == "verified" {
			verified++
		}
	}
	if verified != 1 {
		t.Fatalf("door worker verifications = %d", verified)
	}

	if len(d.TransferIDs) != 2 || len(d.PendingEduIDs) != 2 {
		t.Fatalf("presentation = %+v", d)
	}
	var orderPayable any
	for _, o := range rows(p, "orders") {
		if o["order_no"] == "KRDEM00000" {
			orderPayable = o["payable_amount"]
			if o["status"] != "awaiting_payment" {
				t.Fatalf("order KRDEM00000 = %v", o["status"])
			}
		}
	}
	// The transfers are conditional rows: Strings and Counts include them.
	if !slices.Contains(p.Strings(), "KRDEM00000") || !slices.Contains(p.Strings(), "DEMO-HAVALE-0001") ||
		!slices.Contains(p.Strings(), "DEMO-HAVALE-0002") {
		t.Fatal("transfer texts are not planned")
	}
	if orderPayable != int64(12000) {
		t.Fatalf("order payable = %v", orderPayable)
	}
	ts := asMaps(p.TransferRows())
	if len(ts) != 2 || ts[0]["id"] != d.TransferIDs[0] || ts[0]["amount"] != orderPayable || ts[0]["extracted_order_no"] != "KRDEM00000" ||
		ts[1]["extracted_order_no"] != nil || ts[0]["status"] != "unmatched" || ts[1]["status"] != "unmatched" ||
		ts[0]["entry_method"] != "manual" {
		t.Fatalf("transfers = %v", ts)
	}
	docs := asMaps(p.DocumentRows())
	for i := 0; i < len(docs); i += 2 {
		f, v := docs[i], docs[i+1]
		if f["status"] != "active" || f["scan_status"] != "pending" || f["bucket"] != quarantine || f["purpose"] != "edu_document" ||
			f["attached_module"] != "identity" || f["attached_entity_id"] != v["id"] || f["uploaded_by"] != v["user_id"] ||
			v["status"] != "pending" || v["document_file_id"] != f["id"] || v["university_id"] != ref.Universities[0].ID ||
			!strings.HasPrefix(f["storage_key"].(string), "edu_document/") {
			t.Fatalf("document %d = %v / %v", i/2, f, v)
		}
	}
	img, err := png.Decode(bytes.NewReader(seed.PlaceholderDocument(0)))
	if err != nil || img.Bounds().Dx() < 100 {
		t.Fatalf("placeholder document: %v", err)
	}
	if bytes.Equal(seed.PlaceholderDocument(0), seed.PlaceholderDocument(1)) {
		t.Fatal("the two documents are the same")
	}
}
