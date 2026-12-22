package parties_test

import (
	"bytes"
	"net/http"
	"testing"
	"uuid"

	"koro/internal/parties"
	"koro/internal/platform/crypto"
	"koro/internal/platform/problem/problemtest"
)

// rotatingIndexer is crypto.Indexer under the keys of one step of a rotation
// ("" is the key without an ID, "x2" the one that takes its place).
type rotatingIndexer struct{ *crypto.Indexer }

func (r *rotatingIndexer) use(t *testing.T, active string, ids ...string) {
	t.Helper()
	keys := make([]crypto.Key, len(ids))
	for i, id := range ids {
		keys[i] = crypto.Key{ID: id, Secret: bytes.Repeat([]byte{byte(1 + len(id))}, crypto.MinMACKeySize)}
	}
	x, err := crypto.NewRotatingIndexer(keys, active)
	if err != nil {
		t.Fatal(err)
	}
	r.Indexer = x
}

// individual is a natural person as a payee.
func individual(tckn string) parties.PartyInput {
	return parties.PartyInput{Kind: parties.KindPayee, LegalType: parties.LegalIndividual, Title: "Ali Veli", TCKN: tckn}
}

// TestLegalParty_IndexKeyRotation (BE-313): a national ID is one party's
// through a change of the blind index key and back, whichever key it was
// stored under; the same number sent again is no change of the party.
func TestLegalParty_IndexKeyRotation(t *testing.T) {
	t.Parallel()
	const tcknC = "10000000214"
	idx := &rotatingIndexer{}
	idx.use(t, "", "")
	e := newEnv(t, naturalPersons, func(d *parties.Deps) { d.Indexer = idx })
	fin := actor(t, "finance_admin")
	ctx := ctxOf(t, fin)
	create := func(step, tckn string) parties.PartyView {
		t.Helper()
		v, err := e.svc.AdminCreateParty(ctx, fin, individual(tckn))
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		return v
	}
	taken := func(step, tckn string) {
		t.Helper()
		_, err := e.svc.AdminCreateParty(ctx, fin, individual(tckn))
		if err == nil {
			t.Fatalf("%s: a second party has the national ID", step)
		}
		problemtest.WantProblem(t, err, http.StatusConflict, "parties.tax_id_taken")
	}
	key := func(id uuid.UUID) string {
		t.Helper()
		p, err := e.store.GetParty(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if p.TCKNBidxKey == nil {
			return ""
		}
		return *p.TCKNBidxKey
	}

	first := create("one key", tcknA)
	idx.use(t, "", "", "x2")
	taken("both keys known", tcknA)
	idx.use(t, "x2", "", "x2")
	taken("switched", tcknA)
	second := create("switched", tcknB)
	taken("switched, stored under the new key", tcknB)
	if key(first.Party.ID) != "" || key(second.Party.ID) != "x2" {
		t.Errorf("keys = %q, %q; want the first party's as it was and x2", key(first.Party.ID), key(second.Party.ID))
	}

	same, err := e.svc.AdminUpdateParty(ctx, fin, first.Party.ID, first.ETag, parties.PartyPatch{TCKN: ptr(tcknA)})
	if err != nil || same.ETag != first.ETag || key(first.Party.ID) != "" {
		t.Errorf("the same national ID again = %+v, %v; want no change", same, err)
	}
	_, err = e.svc.AdminUpdateParty(ctx, fin, second.Party.ID, second.ETag, parties.PartyPatch{TCKN: ptr(tcknA)})
	problemtest.WantProblem(t, err, http.StatusConflict, "parties.tax_id_taken")
	if _, err := e.svc.AdminUpdateParty(ctx, fin, first.Party.ID, first.ETag, parties.PartyPatch{TCKN: ptr(tcknC)}); err != nil || key(first.Party.ID) != "x2" {
		t.Errorf("a new national ID = key %q, %v; want x2", key(first.Party.ID), err)
	}

	idx.use(t, "", "", "x2")
	taken("undone, stored under the new key", tcknB)
	taken("undone, stored under the new key", tcknC)
	create("undone, given up under the new key", tcknA)
}
