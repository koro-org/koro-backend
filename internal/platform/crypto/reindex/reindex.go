// Package reindex is the crypto.reindex job (BE-313): after the blind index
// key changed (CRYPTO_BLIND_INDEX_ACTIVE) it moves the stored indexes to the
// key in use, so that the key before can be removed.
//
// An index cannot be turned into the value it was made of, so the job needs
// the values from somewhere (Source):
//
//   - the encrypted column of the same row: every row moves;
//   - a clear column of another table that holds the same kind of value: the
//     rows whose value is there move. A row whose value Koro has nowhere stays
//     under its key: it is found as long as that key is configured, moves when
//     a writer meets the value again, or leaves with its retention.
//
// Properties:
//
//   - Idempotent and resumable. Every row names its key (Column.KeyID), so what
//     is left to do is a query: an interrupted run leaves the rest for the next
//     one, and with nothing left a run is one cheap query per column.
//   - A row moves by one compare-and-swap UPDATE (… WHERE index = old). Readers
//     look for the indexes of every key and writers check them under a lock
//     (crypto.Index, db.LockIndex), so a value is found and stays unique before,
//     during and after its move.
//   - No clear value and no index is logged.
//
// The job runs only while more than one key is configured.
package reindex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"time"

	"gorm.io/gorm"

	"koro/internal/platform/clock"
	"koro/internal/platform/crypto"
	"koro/internal/platform/db"
	"koro/internal/platform/queue"
)

// Job and schedule (01 §7 addition, ticket BE-313).
const (
	JobName = "crypto.reindex"
	// Cron: hourly at :35 (Europe/Istanbul); a run stops after Budget and the
	// next one continues.
	Cron             = "35 * * * *"
	unique           = 55 * time.Minute
	DefaultBatchSize = 500
	DefaultBudget    = 8 * time.Minute
	jobTimeout       = 10 * time.Minute
)

var reIdent = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// Column is one blind index column.
type Column struct {
	// Name identifies the column in logs ("notify.email_suppressions.email_bidx").
	Name string
	// Table, Index and KeyID are SQL identifiers: the table, the index (bytea)
	// and the column that names its key (text; NULL: the key without an ID).
	Table, Index, KeyID string
	// Purpose is the crypto.Indexer purpose of the index.
	Purpose string
	// Source is where the clear values come from.
	Source Source
}

// Source is a column that holds the values an index is made of, in the form
// they are indexed in.
type Source struct {
	// Table, Key and Column are SQL identifiers: the table, its uuid primary
	// key and the column with the value.
	Table, Key, Column string
	// SealPurpose is set when Column is envelope-encrypted (bytea): the purpose
	// before the row's key (rewrap.Column.PurposePrefix). Table is then the
	// index's own table. Without it Column is clear text.
	SealPurpose string
}

func (s Source) sealed() bool { return s.SealPurpose != "" }

// Validate checks the identifiers.
func (c Column) Validate() error {
	for _, id := range []string{c.Table, c.Index, c.KeyID, c.Source.Table, c.Source.Key, c.Source.Column} {
		if !reIdent.MatchString(id) {
			return fmt.Errorf("reindex: column %q: invalid SQL identifier %q", c.Name, id)
		}
	}
	if c.Name == "" || c.Purpose == "" {
		return fmt.Errorf("reindex: column %q needs a name and a purpose", c.Name)
	}
	if c.Source.sealed() && c.Source.Table != c.Table {
		return fmt.Errorf("reindex: column %q: a sealed source is a column of the same row", c.Name)
	}
	return nil
}

// ident quotes an SQL identifier of a declared Column to join it to constant
// SQL. Validate accepted it before any query is made (New, Count): lower-case
// letters, digits and underscores, so there is nothing to escape.
func ident(name string) string { return `"` + name + `"` }

// Indexer is what the job needs from crypto.Indexer.
type Indexer interface {
	ActiveKeyID() *string
	BlindIndex(purpose string, v []byte) crypto.Index
}

// Opener opens the sealed sources (crypto.Envelope).
type Opener interface {
	Open(ctx context.Context, purpose string, sealed []byte) ([]byte, error)
}

// Deps are the job's dependencies.
type Deps struct {
	ORM     *gorm.DB
	Indexer Indexer
	Opener  Opener // nil: no column has a sealed source
	Columns []Column
	Clock   clock.Clock
	Log     *slog.Logger
	// BatchSize and Budget override the defaults (tests).
	BatchSize int
	Budget    time.Duration
}

// Job moves the declared columns.
type Job struct{ d Deps }

// New validates d.
func New(d Deps) (*Job, error) {
	if d.ORM == nil || d.Indexer == nil || d.Clock == nil || d.Log == nil {
		return nil, errors.New("reindex: ORM, Indexer, Clock and Log are required")
	}
	for i, c := range d.Columns {
		if err := c.Validate(); err != nil {
			return nil, err
		}
		if c.Source.sealed() && d.Opener == nil {
			return nil, fmt.Errorf("reindex: column %q has a sealed source and there is no Opener", c.Name)
		}
		if slices.ContainsFunc(d.Columns[:i], func(o Column) bool { return o.Table == c.Table && o.Index == c.Index }) {
			return nil, fmt.Errorf("reindex: column %s.%s declared twice", c.Table, c.Index)
		}
	}
	if d.BatchSize <= 0 || d.BatchSize > 1000 { // 01 §7
		d.BatchSize = DefaultBatchSize
	}
	if d.Budget <= 0 {
		d.Budget = DefaultBudget
	}
	return &Job{d: d}, nil
}

// QueueJob is the scheduled job (low queue: maintenance).
func (j *Job) QueueJob() queue.Job {
	return queue.Job{
		Name: JobName, Cron: Cron, Queue: queue.Low, Unique: unique, Timeout: jobTimeout,
		Handle: func(ctx context.Context) error { _, err := j.Run(ctx); return err },
	}
}

// Result counts one run.
type Result struct {
	Moved    int  // rows moved to the active key
	Failed   int  // rows that could not be moved (left as they are, alarm)
	Left     int  // rows still under another key after the run
	Complete bool // every source was read to the end within the budget
}

// Run moves rows until every column is done or the budget is spent.
func (j *Job) Run(ctx context.Context) (Result, error) {
	res := Result{Complete: true}
	deadline := j.d.Clock.Now().Add(j.d.Budget)
	for _, c := range j.d.Columns {
		left, err := j.stale(ctx, c)
		if err == nil && left > 0 && res.Complete {
			if res.Complete, err = j.column(ctx, c, deadline, &res); err == nil {
				left, err = j.stale(ctx, c)
			}
		}
		if err != nil {
			j.summary(ctx, slog.LevelError, res, err)
			return res, err
		}
		res.Left += left
	}
	level := slog.LevelInfo
	if res.Failed > 0 {
		level = slog.LevelError
	}
	j.summary(ctx, level, res, nil)
	return res, nil
}

func (j *Job) summary(ctx context.Context, level slog.Level, res Result, err error) {
	attrs := []slog.Attr{
		slog.String("job", JobName), slog.String("active_key", keyName(j.d.Indexer.ActiveKeyID())), slog.Int("moved", res.Moved),
		slog.Int("failed", res.Failed), slog.Int("left", res.Left), slog.Bool("complete", res.Complete),
	}
	if res.Failed > 0 {
		attrs = append(attrs, slog.Bool("alarm", true))
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	j.d.Log.LogAttrs(ctx, level, "blind index run", attrs...)
}

func keyName(id *string) string {
	if id == nil {
		return ""
	}
	return *id
}

// Count returns how many indexes of c are stored under each key, by key ID
// ("" for the key without one). It reads no value and no index.
func Count(ctx context.Context, orm *gorm.DB, c Column) (map[string]int, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	var rows []struct {
		KeyID string `gorm:"column:key_id"`
		N     int    `gorm:"column:n"`
	}
	q := `SELECT coalesce(` + ident(c.KeyID) + `, '') AS key_id, count(*) AS n FROM ` + ident(c.Table) +
		` WHERE ` + ident(c.Index) + ` IS NOT NULL GROUP BY 1`
	if err := db.Conn(ctx, orm).Raw(q).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("reindex %s: count: %w", c.Name, db.Translate(err))
	}
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.KeyID] = r.N
	}
	return out, nil
}

// stale counts the rows of c under another key than the active one.
func (j *Job) stale(ctx context.Context, c Column) (int, error) {
	counts, err := Count(ctx, j.d.ORM, c)
	if err != nil {
		return 0, err
	}
	n := 0
	for id, k := range counts {
		if id != keyName(j.d.Indexer.ActiveKeyID()) {
			n += k
		}
	}
	return n, nil
}

// move is a stored index and the one that takes its place.
type move struct {
	old []byte
	to  crypto.Index
}

// column reads the source of c to its end; done=false when the budget ran out.
func (j *Job) column(ctx context.Context, c Column, deadline time.Time, res *Result) (bool, error) {
	read := j.known
	if c.Source.sealed() {
		read = j.sealed
	}
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !j.d.Clock.Now().Before(deadline) {
			return false, nil
		}
		moves, last, err := read(ctx, c, after, res)
		if err != nil {
			return false, err
		}
		if last == "" {
			return true, nil
		}
		after = last
		for _, m := range moves {
			if err := j.move(ctx, c, m, res); err != nil {
				return false, err
			}
		}
	}
}

// move is the compare-and-swap of one index. It cannot run into the UNIQUE
// constraint while every writer knows both keys (config.Crypto.IndexKeys, step
// 1); if it does, two rows hold one value and a person has to look.
func (j *Job) move(ctx context.Context, c Column, m move, res *Result) error {
	index := ident(c.Index)
	q := `UPDATE ` + ident(c.Table) + ` SET ` + index + ` = ?, ` + ident(c.KeyID) + ` = ? WHERE ` + index + ` = ?`
	r := db.Conn(ctx, j.d.ORM).Exec(q, m.to.Sum, m.to.KeyID, m.old)
	switch {
	case r.Error != nil && db.IsUnique(r.Error):
		res.Failed++
		j.d.Log.LogAttrs(ctx, slog.LevelError, "blind index: the value is stored under both keys",
			slog.String("column", c.Name), slog.Bool("alarm", true))
	case r.Error != nil:
		return fmt.Errorf("reindex %s: update: %w", c.Name, db.Translate(r.Error))
	default:
		res.Moved += int(r.RowsAffected) // 0: changed or deleted meanwhile
	}
	return nil
}

// after0 is before every uuid but the nil one.
const after0 = "00000000-0000-0000-0000-000000000000"

// sealed reads the next rows of c under another key and opens their values.
func (j *Job) sealed(ctx context.Context, c Column, after string, res *Result) ([]move, string, error) {
	if after == "" {
		after = after0
	}
	var rows []struct {
		ID     string `gorm:"column:id"`
		Sealed []byte `gorm:"column:sealed"`
		Old    []byte `gorm:"column:old"`
	}
	id, value, index := ident(c.Source.Key), ident(c.Source.Column), ident(c.Index)
	q := `SELECT ` + id + `::text AS id, ` + value + ` AS sealed, ` + index + ` AS old FROM ` + ident(c.Table) + `
		WHERE ` + index + ` IS NOT NULL AND ` + value + ` IS NOT NULL AND ` + ident(c.KeyID) + ` IS DISTINCT FROM CAST( ? AS text) AND ` + id + ` > CAST( ? AS uuid)
		ORDER BY ` + id + ` LIMIT ?`
	if err := db.Conn(ctx, j.d.ORM).Raw(q, j.d.Indexer.ActiveKeyID(), after, j.d.BatchSize).Scan(&rows).Error; err != nil {
		return nil, "", fmt.Errorf("reindex %s: select: %w", c.Name, db.Translate(err))
	}
	last := ""
	var moves []move
	for _, r := range rows {
		last = r.ID
		v, err := j.d.Opener.Open(ctx, c.Source.SealPurpose+r.ID, r.Sealed)
		switch {
		case errors.Is(err, crypto.ErrUnavailable) || ctx.Err() != nil:
			return nil, "", fmt.Errorf("reindex %s: %w", c.Name, err) // stop, retry later
		case err != nil:
			res.Failed++
			j.d.Log.LogAttrs(ctx, slog.LevelError, "blind index: value cannot be opened", slog.String("column", c.Name),
				slog.String("row_key", r.ID), slog.String("error", err.Error()), slog.Bool("alarm", true))
		default:
			moves = append(moves, move{old: r.Old, to: j.d.Indexer.BlindIndex(c.Purpose, v)})
		}
	}
	return moves, last, nil
}

// known reads the next clear values of c's source and looks for their indexes
// under the other keys.
func (j *Job) known(ctx context.Context, c Column, after string, _ *Result) ([]move, string, error) {
	if after == "" {
		after = after0
	}
	var rows []struct {
		ID    string `gorm:"column:id"`
		Value string `gorm:"column:value"`
	}
	id, value, index := ident(c.Source.Key), ident(c.Source.Column), ident(c.Index)
	q := `SELECT ` + id + `::text AS id, ` + value + ` AS value FROM ` + ident(c.Source.Table) +
		` WHERE ` + value + ` IS NOT NULL AND ` + id + ` > CAST( ? AS uuid)
		ORDER BY ` + id + ` LIMIT ?`
	if err := db.Conn(ctx, j.d.ORM).Raw(q, after, j.d.BatchSize).Scan(&rows).Error; err != nil {
		return nil, "", fmt.Errorf("reindex %s: select values: %w", c.Name, db.Translate(err))
	}
	last := ""
	var others [][]byte
	to := map[string]crypto.Index{} // by the index under another key
	for _, r := range rows {
		last = r.ID
		idx := j.d.Indexer.BlindIndex(c.Purpose, []byte(r.Value))
		for _, o := range idx.Others {
			to[string(o)] = idx
			others = append(others, o)
		}
	}
	if len(others) == 0 {
		return nil, last, nil
	}
	var found []struct {
		Old []byte `gorm:"column:old"`
	}
	q = `SELECT ` + index + ` AS old FROM ` + ident(c.Table) + ` WHERE ` + index + ` IN ?`
	if err := db.Conn(ctx, j.d.ORM).Raw(q, others).Scan(&found).Error; err != nil {
		return nil, "", fmt.Errorf("reindex %s: select: %w", c.Name, db.Translate(err))
	}
	moves := make([]move, len(found))
	for i, f := range found {
		moves[i] = move{old: f.Old, to: to[string(f.Old)]}
	}
	return moves, last, nil
}
