//go:build integration

package seed_test

import (
	"context"
	"crypto/sha256"
	"io"
	"maps"
	"testing"
	"time"
	"uuid"

	"koro/db/seed"
	"koro/internal/platform/clock"
	"koro/internal/platform/storage"
	"koro/internal/platform/testutil"
)

// countingPutter counts the objects StageDocuments uploads.
type countingPutter struct {
	*storage.Mem
	puts int
}

func (c *countingPutter) PutObject(ctx context.Context, in storage.PutInput) error {
	c.puts++
	return c.Mem.PutObject(ctx, in)
}

// TestSeedDemo_PresentationIdempotent (BE-283): over a database seeded
// before BE-283, the next run inserts only the presentation rows and
// changes no existing row; a run after that inserts nothing and uploads
// no document again. The scenarios hold in the database: the door worker
// is scanner staff of an upcoming published event, two unmatched transfers
// sit on the demo collection account (one with the unpaid order's code
// and amount), two pending student documents wait for their scan.
func TestSeedDemo_PresentationIdempotent(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	ref := seedCommerceReference(t, d)
	ctx := t.Context()

	// The database as `seed demo` left it before BE-283.
	base := buildWith(t, ref, now, quarantine, false)
	first, err := seed.Apply(ctx, d.Pool, base)
	if err != nil {
		t.Fatal(err)
	}
	if ins, _ := first.Total(); ins != plannedTotal(base) {
		t.Fatalf("base run inserted %d of %d", ins, plannedTotal(base))
	}
	snapshot := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, table := range []string{"organizations", "events", "event_registrations", "registration_tickets", "posts",
			"org_members", "orders", "order_lines", "collection_accounts", "legal_parties", "entitlements"} {
			var v string
			if err := d.Pool.QueryRow(ctx, "SELECT md5(jsonb_agg(to_jsonb(r) ORDER BY r::text)::text) FROM "+table+" r").Scan(&v); err != nil {
				t.Fatal(err)
			}
			out[table] = v
		}
		// The earlier accounts, verifications and profiles (the new ones are @example.test demo.kapi/demo.belge*).
		for name, q := range map[string]string{
			"users":             `SELECT md5(jsonb_agg(to_jsonb(r) ORDER BY r.id)::text) FROM users r WHERE r.id = ANY($1::uuid[])`,
			"edu_verifications": `SELECT md5(jsonb_agg(to_jsonb(r) ORDER BY r.id)::text) FROM edu_verifications r WHERE r.user_id = ANY($1::uuid[])`,
			"student_profiles":  `SELECT md5(jsonb_agg(to_jsonb(r) ORDER BY r.user_id)::text) FROM student_profiles r WHERE r.user_id = ANY($1::uuid[])`,
		} {
			var v string
			if err := d.Pool.QueryRow(ctx, q, baseUsers(base)).Scan(&v); err != nil {
				t.Fatal(err)
			}
			out[name] = v
		}
		return out
	}
	before := snapshot()

	// The next run (a day later) with BE-283.
	objects := &countingPutter{Mem: storage.NewMem(clock.Real())}
	full := buildWith(t, ref, now.Add(24*time.Hour), quarantine, true)
	if err := seed.StageDocuments(ctx, d.Pool, objects, full); err != nil {
		t.Fatal(err)
	}
	second, err := seed.Apply(ctx, d.Pool, full)
	if err != nil {
		t.Fatal(err)
	}
	ins, kept := second.Total()
	if want := plannedTotal(full) - plannedTotal(base); ins != want || kept != plannedTotal(base) || objects.puts != 2 {
		t.Fatalf("BE-283 run: %d inserted (want %d), %d existing (want %d), %d uploads; %+v", ins, want, kept,
			plannedTotal(base), objects.puts, second)
	}
	for table, want := range map[string]int{"users": 3, "edu_verifications": 3, "student_profiles": 1, "event_staff": 1,
		"incoming_bank_transfers": 2, "files": 2} {
		if got := second.Inserted[table]; got != want {
			t.Errorf("%s inserted = %d, want %d", table, got, want)
		}
	}
	if after := snapshot(); !maps.Equal(before, after) {
		for k := range before {
			if before[k] != after[k] {
				t.Errorf("%s changed", k)
			}
		}
	}

	// A third run inserts and uploads nothing.
	again := buildWith(t, ref, now.Add(48*time.Hour), quarantine, true)
	if err := seed.StageDocuments(ctx, d.Pool, objects, again); err != nil {
		t.Fatal(err)
	}
	third, err := seed.Apply(ctx, d.Pool, again)
	if err != nil {
		t.Fatal(err)
	}
	if ins, kept := third.Total(); ins != 0 || kept != plannedTotal(again) || objects.puts != 2 || len(third.Notes) != 0 {
		t.Fatalf("third run: %d inserted, %d existing (plan %d), %d uploads, notes %v", ins, kept, plannedTotal(again), objects.puts, third.Notes)
	}

	count := func(query string, want int, args ...any) {
		t.Helper()
		var got int
		if err := d.Pool.QueryRow(ctx, query, args...).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: %d, want %d (%v)", query, got, want, err)
		}
	}
	p := full.Demo.Presentation
	// listMyStaffEvents' store query (events.gormStore.ListStaffEvents) and
	// the scanner role getEvent's door_access derives from.
	count(`SELECT count(*) FROM events e JOIN event_staff s ON s.event_id = e.id
		JOIN users u ON u.id = s.user_id
		WHERE u.email = $1 AND u.status = 'active' AND u.password_hash IS NOT NULL AND s.role = 'scanner'
		AND e.status = 'published' AND e.ends_at > $2 AND e.checkin_enabled AND e.attendance_finalized_at IS NULL
		AND s.org_id = e.org_id AND e.id = $3
		AND EXISTS (SELECT 1 FROM registration_tickets k WHERE k.event_id = e.id AND k.status = 'active')`,
		1, seed.DoorEmail, now.Add(48*time.Hour), p.DoorEventID)
	count(`SELECT count(*) FROM edu_verifications v JOIN users u ON u.id = v.user_id
		WHERE u.email = $1 AND v.status = 'verified'`, 1, seed.DoorEmail)
	count(`SELECT count(*) FROM incoming_bank_transfers t JOIN collection_accounts a ON a.id = t.collection_account_id
		JOIN orders o ON o.order_no = t.extracted_order_no
		WHERE t.status = 'unmatched' AND a.status = 'active' AND a.iban = $1 AND o.status = 'awaiting_payment'
		AND t.amount = o.payable_amount AND t.id = $2`, 1, seed.CollectionIBAN, p.TransferIDs[0])
	count(`SELECT count(*) FROM incoming_bank_transfers WHERE status = 'unmatched' AND extracted_order_no IS NULL AND id = $1`,
		1, p.TransferIDs[1])
	count(`SELECT count(*) FROM edu_verifications v JOIN files f ON f.id = v.document_file_id
		JOIN users u ON u.id = v.user_id
		WHERE v.status = 'pending' AND v.method = 'document' AND v.id = ANY($1) AND u.birth_date IS NOT NULL
		AND f.status = 'active' AND f.scan_status = 'pending' AND f.purpose = 'edu_document' AND f.bucket = $2
		AND f.attached_module = 'identity' AND f.attached_entity_id = v.id AND f.uploaded_by = v.user_id
		AND NOT EXISTS (SELECT 1 FROM student_profiles sp WHERE sp.user_id = v.user_id)`, 2, uuidStrings(p.PendingEduIDs), quarantine)
	// Each staged object is the bytes its row describes (the scan job reads
	// it from quarantine and checks size and SHA-256).
	rows, err := d.Pool.Query(ctx, `SELECT bucket, storage_key, size_bytes, sha256 FROM files WHERE purpose = 'edu_document'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var bucket, key string
		var size int64
		var sum []byte
		if err := rows.Scan(&bucket, &key, &size, &sum); err != nil {
			t.Fatal(err)
		}
		rc, _, err := objects.Open(ctx, bucket, key)
		if err != nil {
			t.Fatalf("object %s: %v", key, err)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		got := sha256.Sum256(data)
		if int64(len(data)) != size || string(got[:]) != string(sum) {
			t.Fatalf("object %s does not match its row", key)
		}
		n++
	}
	if n != 2 {
		t.Fatalf("%d documents", n)
	}
}

// TestSeedDemo_PresentationSkipsWithoutPreconditions (BE-283): without
// staged objects the documents are skipped (noted, nothing inserted, the
// accounts are still there); on an operator's collection account no demo
// transfer is recorded.
func TestSeedDemo_PresentationSkipsWithoutPreconditions(t *testing.T) {
	t.Parallel()
	d := testutil.NewDB(t)
	ref := seedCommerceReference(t, d)
	p := buildWith(t, ref, now, quarantine, true)
	// An operator's approved account exists: the demo account is never created.
	applyCollection(t, d, &seed.Plan{Rows: p.Rows, After: p.After})
	collectionExec(t, d, `INSERT INTO legal_parties (kind,legal_type,org_id,title,status,created_by)
		SELECT 'platform','company',$1,'ÖRNEK Mevcut platform','draft',id FROM users WHERE email = $2`, ref.PlatformOrgID, seed.FinanceEmail1)
	collectionExec(t, d, `INSERT INTO collection_accounts (label,legal_party_id,iban,holder_name,bank_name,created_by)
		SELECT 'ÖRNEK Mevcut hesap',p.id,'TR470000000000000000000000','ÖRNEK Operatör','ÖRNEK Banka',u.id
		FROM legal_parties p CROSS JOIN users u WHERE p.kind = 'platform' AND u.email = $1`, seed.FinanceEmail1)
	collectionExec(t, d, `UPDATE collection_accounts SET status = 'active', is_default = true,
		approved_by = (SELECT id FROM users WHERE email = $1), approved_at = now()`, seed.FinanceEmail2)
	res := applyCollection(t, d, p)
	if ins, _ := res.Total(); ins != 0 {
		t.Fatalf("inserted %d", ins)
	}
	if res.Skipped["incoming_bank_transfers"] != 2 || res.Skipped["files"] != 2 || res.Skipped["edu_verifications"] != 2 || len(res.Notes) != 2 {
		t.Fatalf("skipped = %v, notes = %v", res.Skipped, res.Notes)
	}
	var n int
	if err := d.Pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM incoming_bank_transfers) + (SELECT count(*) FROM files)
		+ (SELECT count(*) FROM edu_verifications WHERE status = 'pending')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows written without their precondition: %d (%v)", n, err)
	}
}

// baseUsers are the account IDs of a plan.
func baseUsers(p *seed.Plan) []string {
	var out []string
	for _, r := range rows(p, "users") {
		out = append(out, r["id"].(uuid.UUID).String())
	}
	return out
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}
