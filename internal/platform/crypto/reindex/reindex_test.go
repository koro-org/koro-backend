package reindex_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"koro/internal/platform/clock"
	"koro/internal/platform/crypto"
	"koro/internal/platform/crypto/reindex"
	"koro/internal/platform/obs"
)

// secret is the key of an ID in the tests.
func secret(id string) []byte { return bytes.Repeat([]byte{byte(1 + len(id))}, crypto.MinMACKeySize) }

func indexer(t *testing.T, active string, ids ...string) *crypto.Indexer {
	t.Helper()
	keys := make([]crypto.Key, len(ids))
	for i, id := range ids {
		keys[i] = crypto.Key{ID: id, Secret: secret(id)}
	}
	x, err := crypto.NewRotatingIndexer(keys, active)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func envelope(t *testing.T) *crypto.Envelope {
	t.Helper()
	kek, err := crypto.NewLocalKEK([]crypto.Key{{ID: "test", Secret: bytes.Repeat([]byte{9}, crypto.KeySize)}})
	if err != nil {
		t.Fatal(err)
	}
	env, err := crypto.NewEnvelope(kek)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

const (
	purpose     = "test.value"
	sealPurpose = "test.value_enc:"
)

var (
	// rows has the sealed value beside its index.
	rows = reindex.Column{Name: "test.reindex_rows.value_bidx", Table: "reindex_rows", Index: "value_bidx", KeyID: "value_bidx_key",
		Purpose: purpose, Source: reindex.Source{Table: "reindex_rows", Key: "id", Column: "value_enc", SealPurpose: sealPurpose}}
	// marks has no value; some of them are in reindex_people.
	marks = reindex.Column{Name: "test.reindex_marks.value_bidx", Table: "reindex_marks", Index: "value_bidx", KeyID: "value_bidx_key",
		Purpose: purpose, Source: reindex.Source{Table: "reindex_people", Key: "id", Column: "value"}}
)

func TestReindex_Declarations(t *testing.T) {
	t.Parallel()
	deps := func(cols ...reindex.Column) reindex.Deps {
		return reindex.Deps{ORM: &gorm.DB{}, Indexer: indexer(t, "x2", "", "x2"), Opener: envelope(t), Columns: cols,
			Clock: clock.NewFake(time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)), Log: obs.Discard()}
	}
	j, err := reindex.New(deps(rows, marks))
	if err != nil {
		t.Fatal(err)
	}
	if q := j.QueueJob(); q.Name != "crypto.reindex" || q.Validate() != nil {
		t.Errorf("job = %+v, %v", q, q.Validate())
	}

	quoted, unnamed, elsewhere := rows, rows, rows
	quoted.KeyID, unnamed.Purpose, elsewhere.Source.Table = `k"; DROP`, "", "reindex_people"
	noOpener, noIndexer := deps(rows), deps(rows)
	noOpener.Opener, noIndexer.Indexer = nil, nil
	for name, c := range map[string]struct {
		d    reindex.Deps
		want string
	}{
		"an identifier that is none":        {deps(quoted), "invalid SQL identifier"},
		"no purpose":                        {deps(unnamed), "needs a name and a purpose"},
		"a sealed source in another table":  {deps(elsewhere), "of the same row"},
		"a column twice":                    {deps(rows, rows), "declared twice"},
		"a sealed source without an opener": {noOpener, "no Opener"},
		"no indexer":                        {noIndexer, "are required"},
	} {
		if _, err := reindex.New(c.d); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}
