package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

const (
	dim       = 1024
	maxDocs   = 20
	maxUpload = 2 << 20
	maxChunks = 180
)

var (
	errCapacity = errors.New("workspace document limit reached")
	errQuota    = errors.New("daily free-mode allowance reached")
	errMissing  = errors.New("document not found")
	errStale    = errors.New("job lease no longer owned")
)

type Document struct {
	ID       int64     `json:"id"`
	Name     string    `json:"name"`
	Status   string    `json:"status"`
	Attempts int       `json:"attempts"`
	Error    string    `json:"error,omitempty"`
	Created  time.Time `json:"created"`
}
type Job struct {
	Document
	Raw     []byte
	Version int
}
type Passage struct {
	ID         int64  `json:"id"`
	DocumentID int64  `json:"document_id"`
	Name       string `json:"name"`
	Page       int    `json:"page"`
	Text       string `json:"text"`
}
type Chunk struct {
	Page   int
	Text   string
	Vector []float32
}
type Store struct{ db *sql.DB }

func openStore(ctx context.Context, dsn, profile string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, errors.New("database configuration invalid")
	}
	db.SetMaxOpenConns(6)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(time.Minute)
	s := &Store{db}
	if err = s.migrate(ctx, profile); err != nil {
		db.Close()
		return nil, errors.New("database unavailable, pgvector missing, or embedding profile incompatible")
	}
	return s, nil
}
func (s *Store) migrate(ctx context.Context, profile string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	queries := []string{
		"SELECT pg_advisory_xact_lock(7801457701)",
		"CREATE EXTENSION IF NOT EXISTS vector",
		"CREATE SCHEMA IF NOT EXISTS knowledgepilot",
		"CREATE TABLE IF NOT EXISTS knowledgepilot.config (singleton boolean PRIMARY KEY CHECK(singleton), profile text NOT NULL)",
		`CREATE TABLE IF NOT EXISTS knowledgepilot.documents (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			name text NOT NULL, digest text NOT NULL UNIQUE, raw bytea,
			status text NOT NULL CHECK(status IN ('queued','processing','ready','failed')),
			attempts int NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 3),
			version int NOT NULL DEFAULT 0, created timestamptz NOT NULL DEFAULT clock_timestamp(),
			available timestamptz NOT NULL DEFAULT clock_timestamp(), lease timestamptz, error text NOT NULL DEFAULT '',
			CHECK ((status IN ('queued','processing') AND raw IS NOT NULL) OR (status IN ('ready','failed') AND raw IS NULL)),
			CHECK ((status='processing')=(lease IS NOT NULL))
		)`,
		`CREATE TABLE IF NOT EXISTS knowledgepilot.chunks (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			document_id bigint NOT NULL REFERENCES knowledgepilot.documents(id) ON DELETE CASCADE,
			page int NOT NULL CHECK(page>=1), body text NOT NULL,
			embedding vector(1024) NOT NULL,
			words tsvector GENERATED ALWAYS AS (to_tsvector('simple',body)) STORED
		)`,
		"CREATE INDEX IF NOT EXISTS kp_chunks_document ON knowledgepilot.chunks(document_id)",
		"CREATE INDEX IF NOT EXISTS kp_chunks_words ON knowledgepilot.chunks USING gin(words)",
		`CREATE TABLE IF NOT EXISTS knowledgepilot.allowance (
			day date NOT NULL, kind text NOT NULL, calls int NOT NULL, units bigint NOT NULL,
			PRIMARY KEY(day,kind)
		)`,
	}
	for _, q := range queries {
		if _, err = tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO knowledgepilot.config VALUES(TRUE,$1) ON CONFLICT DO NOTHING", profile); err != nil {
		return err
	}
	var stored string
	if err = tx.QueryRowContext(ctx, "SELECT profile FROM knowledgepilot.config WHERE singleton").Scan(&stored); err != nil {
		return err
	}
	if stored != profile {
		return errors.New("embedding profile mismatch")
	}
	return tx.Commit()
}

const docCols = "id,name,status,attempts,error,created"

type scanner interface{ Scan(...any) error }

func scanDoc(row scanner) (Document, error) {
	var d Document
	err := row.Scan(&d.ID, &d.Name, &d.Status, &d.Attempts, &d.Error, &d.Created)
	return d, err
}
func (s *Store) Upload(ctx context.Context, name string, b []byte) (Document, bool, error) {
	h := sha256.Sum256(b)
	digest := hex.EncodeToString(h[:])
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Document{}, false, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(7801457702)"); err != nil {
		return Document{}, false, err
	}
	d, err := scanDoc(tx.QueryRowContext(ctx, "SELECT "+docCols+" FROM knowledgepilot.documents WHERE digest=$1", digest))
	if err == nil {
		return d, true, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return d, false, err
	}
	var n int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM knowledgepilot.documents").Scan(&n); err != nil {
		return d, false, err
	}
	if n >= maxDocs {
		return d, false, errCapacity
	}
	d, err = scanDoc(tx.QueryRowContext(ctx, "INSERT INTO knowledgepilot.documents(name,digest,raw,status) VALUES($1,$2,$3,'queued') RETURNING "+docCols, name, digest, b))
	if err != nil {
		return d, false, err
	}
	return d, false, tx.Commit()
}
func (s *Store) List(ctx context.Context) ([]Document, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+docCols+" FROM knowledgepilot.documents ORDER BY id DESC LIMIT $1", maxDocs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Document{}
	for rows.Next() {
		d, e := scanDoc(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
func (s *Store) Delete(ctx context.Context, id int64) error {
	r, err := s.db.ExecContext(ctx, "DELETE FROM knowledgepilot.documents WHERE id=$1", id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return errMissing
	}
	return err
}
func (s *Store) Claim(ctx context.Context) (Job, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, false, err
	}
	defer tx.Rollback()
	// Recover expired jobs; concurrent workers skip rows already locked.
	_, err = tx.ExecContext(ctx, `UPDATE knowledgepilot.documents SET
		status=CASE WHEN attempts>=3 THEN 'failed' ELSE 'queued' END,
		raw=CASE WHEN attempts>=3 THEN NULL ELSE raw END,
		lease=NULL,available=clock_timestamp()+interval '5 seconds',error='worker interrupted'
		WHERE id IN (SELECT id FROM knowledgepilot.documents WHERE status='processing' AND lease<=clock_timestamp() FOR UPDATE SKIP LOCKED)`)
	if err != nil {
		return Job{}, false, err
	}
	var j Job
	q := `WITH next AS (SELECT id FROM knowledgepilot.documents WHERE status='queued' AND attempts<3 AND available<=clock_timestamp() ORDER BY available,id LIMIT 1 FOR UPDATE SKIP LOCKED)
	UPDATE knowledgepilot.documents d SET status='processing',attempts=attempts+1,version=version+1,lease=clock_timestamp()+interval '90 seconds',error=''
	WHERE d.id=(SELECT id FROM next) RETURNING ` + docCols + ",raw,version"
	err = tx.QueryRowContext(ctx, q).Scan(&j.ID, &j.Name, &j.Status, &j.Attempts, &j.Error, &j.Created, &j.Raw, &j.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, tx.Commit()
	}
	if err != nil {
		return j, false, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, false, err
	}
	return j, true, nil
}
func vectorLiteral(v []float32) (string, error) {
	if len(v) != dim {
		return "", errors.New("invalid embedding dimension")
	}
	var b strings.Builder
	b.WriteByte('[')
	var norm float64
	for i, f := range v {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return "", errors.New("invalid embedding value")
		}
		norm += float64(f) * float64(f)
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	if norm == 0 {
		return "", errors.New("empty embedding")
	}
	b.WriteByte(']')
	return b.String(), nil
}
func (s *Store) Complete(ctx context.Context, j Job, chunks []Chunk) error {
	if len(chunks) == 0 || len(chunks) > maxChunks {
		return errors.New("invalid chunk count")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock first, then check the authoritative database clock.
	var version int
	var status string
	if err = tx.QueryRowContext(ctx, "SELECT version,status FROM knowledgepilot.documents WHERE id=$1 FOR UPDATE", j.ID).Scan(&version, &status); err != nil {
		return err
	}
	if version != j.Version || status != "processing" {
		return errStale
	}
	var valid bool
	if err = tx.QueryRowContext(ctx, "SELECT lease>clock_timestamp() FROM knowledgepilot.documents WHERE id=$1", j.ID).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return errStale
	}
	for _, c := range chunks {
		v, e := vectorLiteral(c.Vector)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO knowledgepilot.chunks(document_id,page,body,embedding) VALUES($1,$2,$3,$4::vector)", j.ID, c.Page, c.Text, v); e != nil {
			return e
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE knowledgepilot.documents SET status='ready',raw=NULL,lease=NULL,error='' WHERE id=$1", j.ID)
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Fail(ctx context.Context, j Job, terminal bool, message string) error {
	r, err := s.db.ExecContext(ctx, `UPDATE knowledgepilot.documents SET
		status=CASE WHEN $3 OR attempts>=3 THEN 'failed' ELSE 'queued' END,
		raw=CASE WHEN $3 OR attempts>=3 THEN NULL ELSE raw END,lease=NULL,
		available=clock_timestamp()+interval '15 seconds',error=$4
		WHERE id=$1 AND version=$2 AND status='processing' AND lease>clock_timestamp()`, j.ID, j.Version, terminal, message)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return errStale
	}
	return err
}

// Exact vector and full-text ranks are fused; only ready, selected documents
// can contribute. An ANN index is deliberately unnecessary for this bounded MVP.
func (s *Store) Search(ctx context.Context, ids []int64, q string, v []float32) ([]Passage, error) {
	vec, err := vectorLiteral(v)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `WITH semantic AS (
		SELECT c.id,row_number() OVER(ORDER BY c.embedding <=> $2::vector,c.id) AS rank
		FROM knowledgepilot.chunks c JOIN knowledgepilot.documents d ON d.id=c.document_id
		WHERE d.status='ready' AND c.document_id=ANY($1::bigint[]) AND c.embedding <=> $2::vector < 0.9 ORDER BY rank LIMIT 12
	), lexical AS (
		SELECT c.id,row_number() OVER(ORDER BY ts_rank_cd(c.words,plainto_tsquery('simple',$3)) DESC,c.id) AS rank
		FROM knowledgepilot.chunks c JOIN knowledgepilot.documents d ON d.id=c.document_id
		WHERE d.status='ready' AND c.document_id=ANY($1::bigint[]) AND c.words @@ plainto_tsquery('simple',$3) ORDER BY rank LIMIT 12
	), scores AS (SELECT id,sum(1.0/(60+rank)) score FROM (SELECT * FROM semantic UNION ALL SELECT * FROM lexical) x GROUP BY id)
	SELECT c.id,c.document_id,d.name,c.page,c.body FROM scores s JOIN knowledgepilot.chunks c ON c.id=s.id
	JOIN knowledgepilot.documents d ON d.id=c.document_id ORDER BY s.score DESC,c.id LIMIT 6`, ids, vec, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Passage{}
	for rows.Next() {
		var p Passage
		if err = rows.Scan(&p.ID, &p.DocumentID, &p.Name, &p.Page, &p.Text); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Reserve before any provider call, including failed and canceled calls.
func (s *Store) Reserve(ctx context.Context, kind string, units int64) error {
	var capCalls int
	var capUnits int64
	switch kind {
	case "chat":
		capCalls, capUnits = 40, 180000
	case "embed":
		capCalls, capUnits = 60, 240000
	default:
		return errors.New("unknown allowance kind")
	}
	if units <= 0 || units > capUnits {
		return errQuota
	}
	var used int
	err := s.db.QueryRowContext(ctx, `INSERT INTO knowledgepilot.allowance(day,kind,calls,units)
	VALUES ((clock_timestamp() AT TIME ZONE 'UTC')::date,$1,1,$2)
	ON CONFLICT(day,kind) DO UPDATE SET calls=knowledgepilot.allowance.calls+1,units=knowledgepilot.allowance.units+$2
	WHERE knowledgepilot.allowance.calls<$3 AND knowledgepilot.allowance.units+$2<=$4 RETURNING calls`, kind, units, capCalls, capUnits).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return errQuota
	}
	return err
}
func (s *Store) Ready(ctx context.Context) error { return s.db.PingContext(ctx) }
func (s *Store) Usage(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT kind,calls FROM knowledgepilot.allowance WHERE day=(clock_timestamp() AT TIME ZONE 'UTC')::date")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{"chat": 0, "embed": 0}
	for rows.Next() {
		var k string
		var n int
		if err = rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}
func validIDs(ids []int64) bool {
	if len(ids) == 0 || len(ids) > maxDocs {
		return false
	}
	seen := map[int64]bool{}
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
func (p Passage) Label() string { return fmt.Sprintf("%s · %d", p.Name, p.Page) }
