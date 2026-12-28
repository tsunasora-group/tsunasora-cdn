package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

var (
	ErrExists   = errors.New("already exists")
	ErrNotFound = errors.New("not found")
)

type ServiceSummary struct {
	Name      string    `json:"name"`
	FileCount int       `json:"fileCount"`
	CreatedAt time.Time `json:"createdAt"`
}

// PurgePending is a deleted file whose cache purge could not be
// confirmed (CF token unconfigured or purge failed). It stays listed
// until a purge retry succeeds or it is force-deleted.
type PurgePending struct {
	URL       string    `json:"url"`
	Path      string    `json:"path"`
	Kind      string    `json:"kind"` // file | named | root
	Service   string    `json:"service,omitempty"`
	Name      string    `json:"name"`
	DeletedAt time.Time `json:"deletedAt"`
	LastError string    `json:"lastError,omitempty"`
}

type RegisteredFile struct {
	Service  string
	Original string
}

// Store is the metadata store. Implementations: SQLite (default),
// MySQL and PostgreSQL, selected by DATABASE_URL.
type Store interface {
	CreateService(name, keyHash string, createdAt time.Time) error
	ListServices() ([]ServiceSummary, error)
	ServiceExists(name string) (bool, error)
	SetKeyHash(name, keyHash string) error
	FindServiceByKeyHash(keyHash string) (string, bool, error)
	GetFile(service, identifier string) (*FileMeta, bool, error)
	InsertFile(service string, meta *FileMeta) error
	UpdateOriginalName(service, identifier, original string) error
	ListFiles(service string) ([]*FileMeta, error)
	DeleteFile(service, identifier string) error
	RegisteredFiles() (map[string]RegisteredFile, error)
	UpsertNamedFile(service string, meta *RootFileMeta) error
	ListNamedFiles(service string) ([]*RootFileMeta, error)
	GetNamedFile(service, name string) (*RootFileMeta, bool, error)
	DeleteNamedFile(service, name string) error
	CountBindings(service, identifier string) (int, error)
	UpsertRootFile(meta *RootFileMeta) error
	ListRootFiles() ([]*RootFileMeta, error)
	GetRootFile(name string) (*RootFileMeta, bool, error)
	DeleteRootFile(name string) error
	AddPurgePending(p *PurgePending) error
	ListPurgePending() ([]*PurgePending, error)
	DeletePurgePending(url string) error
	Close() error
}

type sqlStore struct {
	db      *sql.DB
	dialect string // sqlite | mysql | postgres
}

func (s *sqlStore) q(query string) string {
	if s.dialect != "postgres" {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func (s *sqlStore) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS services (
			name VARCHAR(63) PRIMARY KEY,
			api_key_hash VARCHAR(64) NOT NULL DEFAULT '',
			created_at VARCHAR(40) NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS files (
			service VARCHAR(63) NOT NULL,
			identifier VARCHAR(64) NOT NULL,
			ext VARCHAR(16) NOT NULL,
			original_name VARCHAR(512) NOT NULL,
			size BIGINT NOT NULL,
			content_type VARCHAR(128) NOT NULL,
			url VARCHAR(512) NOT NULL,
			created_at VARCHAR(40) NOT NULL,
			PRIMARY KEY (service, identifier)
		)`,
		`CREATE TABLE IF NOT EXISTS root_files (
			name VARCHAR(128) PRIMARY KEY,
			original_name VARCHAR(512) NOT NULL,
			size BIGINT NOT NULL,
			content_type VARCHAR(128) NOT NULL,
			url VARCHAR(512) NOT NULL,
			created_at VARCHAR(40) NOT NULL,
			updated_at VARCHAR(40) NOT NULL
		)`,
	}
	stmts = append(stmts, `CREATE TABLE IF NOT EXISTS named_files (
			service VARCHAR(63) NOT NULL,
			name VARCHAR(128) NOT NULL,
			original_name VARCHAR(512) NOT NULL,
			size BIGINT NOT NULL,
			content_type VARCHAR(128) NOT NULL,
			url VARCHAR(512) NOT NULL,
			created_at VARCHAR(40) NOT NULL,
			updated_at VARCHAR(40) NOT NULL,
			PRIMARY KEY (service, name)
		)`)
	stmts = append(stmts, `CREATE TABLE IF NOT EXISTS purge_pending (
			url VARCHAR(512) PRIMARY KEY,
			path VARCHAR(512) NOT NULL,
			kind VARCHAR(16) NOT NULL,
			service VARCHAR(63) NOT NULL DEFAULT '',
			name VARCHAR(512) NOT NULL,
			deleted_at VARCHAR(40) NOT NULL,
			last_error VARCHAR(512) NOT NULL DEFAULT ''
		)`)
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return err
		}
	}
	// Identifiers grew from 16 to full 64 hex chars; widen existing tables.
	// SQLite ignores VARCHAR length, so only MySQL/PostgreSQL need this.
	var alter string
	switch s.dialect {
	case "mysql":
		alter = `ALTER TABLE files MODIFY identifier VARCHAR(64) NOT NULL`
	case "postgres":
		alter = `ALTER TABLE files ALTER COLUMN identifier TYPE VARCHAR(64)`
	}
	if alter != "" {
		if _, err := s.db.Exec(alter); err != nil {
			return err
		}
	}
	// named_files.bound_identifier: hash identifier a named file binds to
	// ('' for direct uploads). Ignore "already exists" style errors.
	if _, err := s.db.Exec(`ALTER TABLE named_files ADD COLUMN bound_identifier VARCHAR(64) NOT NULL DEFAULT ''`); err != nil {
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "duplicate") && !strings.Contains(msg, "already exists") {
			return err
		}
	}
	return nil
}

func fmtTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTime(v string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, v)
	return t
}

func isDuplicateErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate")
}

func (s *sqlStore) CreateService(name, keyHash string, createdAt time.Time) error {
	_, err := s.db.Exec(s.q(`INSERT INTO services (name, api_key_hash, created_at) VALUES (?, ?, ?)`),
		name, keyHash, fmtTime(createdAt))
	if err != nil && isDuplicateErr(err) {
		return ErrExists
	}
	return err
}

func (s *sqlStore) ListServices() ([]ServiceSummary, error) {
	rows, err := s.db.Query(`SELECT s.name, s.created_at, COUNT(f.identifier)
		FROM services s LEFT JOIN files f ON f.service = s.name
		GROUP BY s.name, s.created_at ORDER BY s.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ServiceSummary{}
	for rows.Next() {
		var name, created string
		var count int
		if err := rows.Scan(&name, &created, &count); err != nil {
			return nil, err
		}
		out = append(out, ServiceSummary{Name: name, FileCount: count, CreatedAt: parseTime(created)})
	}
	return out, rows.Err()
}

func (s *sqlStore) ServiceExists(name string) (bool, error) {
	var one int
	err := s.db.QueryRow(s.q(`SELECT 1 FROM services WHERE name = ?`), name).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (s *sqlStore) SetKeyHash(name, keyHash string) error {
	res, err := s.db.Exec(s.q(`UPDATE services SET api_key_hash = ? WHERE name = ?`), keyHash, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) FindServiceByKeyHash(keyHash string) (string, bool, error) {
	var name string
	err := s.db.QueryRow(s.q(`SELECT name FROM services WHERE api_key_hash = ? AND api_key_hash <> ''`), keyHash).Scan(&name)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return name, err == nil, err
}

func scanFile(rows interface{ Scan(...any) error }) (*FileMeta, error) {
	var m FileMeta
	var created string
	err := rows.Scan(&m.Identifier, &m.Ext, &m.Original, &m.Size, &m.ContentType, &m.URL, &created)
	if err != nil {
		return nil, err
	}
	m.CreatedAt = parseTime(created)
	return &m, nil
}

const fileColumns = `identifier, ext, original_name, size, content_type, url, created_at`

func (s *sqlStore) GetFile(service, identifier string) (*FileMeta, bool, error) {
	row := s.db.QueryRow(s.q(`SELECT `+fileColumns+` FROM files WHERE service = ? AND identifier = ?`), service, identifier)
	meta, err := scanFile(row)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	return meta, err == nil, err
}

func (s *sqlStore) InsertFile(service string, meta *FileMeta) error {
	query := `INSERT INTO files (service, identifier, ext, original_name, size, content_type, url, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
	if s.dialect == "mysql" {
		query += ` ON DUPLICATE KEY UPDATE original_name = VALUES(original_name)`
	} else {
		query += ` ON CONFLICT (service, identifier) DO UPDATE SET original_name = excluded.original_name`
	}
	_, err := s.db.Exec(s.q(query), service, meta.Identifier, meta.Ext, meta.Original,
		meta.Size, meta.ContentType, meta.URL, fmtTime(meta.CreatedAt))
	return err
}

func (s *sqlStore) UpdateOriginalName(service, identifier, original string) error {
	_, err := s.db.Exec(s.q(`UPDATE files SET original_name = ? WHERE service = ? AND identifier = ?`),
		original, service, identifier)
	return err
}

func (s *sqlStore) ListFiles(service string) ([]*FileMeta, error) {
	rows, err := s.db.Query(s.q(`SELECT `+fileColumns+` FROM files WHERE service = ? ORDER BY created_at DESC`), service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*FileMeta{}
	for rows.Next() {
		meta, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, meta)
	}
	return out, rows.Err()
}

func (s *sqlStore) DeleteFile(service, identifier string) error {
	_, err := s.db.Exec(s.q(`DELETE FROM files WHERE service = ? AND identifier = ?`), service, identifier)
	return err
}

func (s *sqlStore) RegisteredFiles() (map[string]RegisteredFile, error) {
	rows, err := s.db.Query(`SELECT service, identifier, ext, original_name FROM files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]RegisteredFile{}
	for rows.Next() {
		var service, identifier, ext, original string
		if err := rows.Scan(&service, &identifier, &ext, &original); err != nil {
			return nil, err
		}
		out[service+"/"+identifier+ext] = RegisteredFile{Service: service, Original: original}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	named, err := s.db.Query(`SELECT service, name, original_name FROM named_files`)
	if err != nil {
		return nil, err
	}
	defer named.Close()
	for named.Next() {
		var service, name, original string
		if err := named.Scan(&service, &name, &original); err != nil {
			return nil, err
		}
		out[service+"/"+name] = RegisteredFile{Service: service, Original: original}
	}
	return out, named.Err()
}

func (s *sqlStore) UpsertNamedFile(service string, meta *RootFileMeta) error {
	query := `INSERT INTO named_files (service, name, original_name, size, content_type, url, created_at, updated_at, bound_identifier)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if s.dialect == "mysql" {
		query += ` ON DUPLICATE KEY UPDATE original_name = VALUES(original_name),
			size = VALUES(size), content_type = VALUES(content_type),
			url = VALUES(url), updated_at = VALUES(updated_at), bound_identifier = VALUES(bound_identifier)`
	} else {
		query += ` ON CONFLICT (service, name) DO UPDATE SET original_name = excluded.original_name,
			size = excluded.size, content_type = excluded.content_type,
			url = excluded.url, updated_at = excluded.updated_at, bound_identifier = excluded.bound_identifier`
	}
	_, err := s.db.Exec(s.q(query), service, meta.Name, meta.Original, meta.Size,
		meta.ContentType, meta.URL, fmtTime(meta.CreatedAt), fmtTime(meta.UpdatedAt), meta.BoundIdentifier)
	return err
}

func (s *sqlStore) CountBindings(service, identifier string) (int, error) {
	var n int
	err := s.db.QueryRow(s.q(`SELECT COUNT(*) FROM named_files WHERE service = ? AND bound_identifier = ?`), service, identifier).Scan(&n)
	return n, err
}

func (s *sqlStore) ListNamedFiles(service string) ([]*RootFileMeta, error) {
	rows, err := s.db.Query(s.q(`SELECT `+namedFileColumns+` FROM named_files n LEFT JOIN files f ON f.service = n.service AND f.identifier = n.bound_identifier WHERE n.service = ? ORDER BY n.name`), service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*RootFileMeta{}
	for rows.Next() {
		meta, err := scanNamedFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, meta)
	}
	return out, rows.Err()
}

func (s *sqlStore) GetNamedFile(service, name string) (*RootFileMeta, bool, error) {
	row := s.db.QueryRow(s.q(`SELECT `+namedFileColumns+` FROM named_files n LEFT JOIN files f ON f.service = n.service AND f.identifier = n.bound_identifier WHERE n.service = ? AND n.name = ?`), service, name)
	meta, err := scanNamedFile(row)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	return meta, err == nil, err
}

func (s *sqlStore) DeleteNamedFile(service, name string) error {
	_, err := s.db.Exec(s.q(`DELETE FROM named_files WHERE service = ? AND name = ?`), service, name)
	return err
}

func (s *sqlStore) UpsertRootFile(meta *RootFileMeta) error {
	query := `INSERT INTO root_files (name, original_name, size, content_type, url, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	if s.dialect == "mysql" {
		query += ` ON DUPLICATE KEY UPDATE original_name = VALUES(original_name),
			size = VALUES(size), content_type = VALUES(content_type),
			url = VALUES(url), updated_at = VALUES(updated_at)`
	} else {
		query += ` ON CONFLICT (name) DO UPDATE SET original_name = excluded.original_name,
			size = excluded.size, content_type = excluded.content_type,
			url = excluded.url, updated_at = excluded.updated_at`
	}
	_, err := s.db.Exec(s.q(query), meta.Name, meta.Original, meta.Size,
		meta.ContentType, meta.URL, fmtTime(meta.CreatedAt), fmtTime(meta.UpdatedAt))
	return err
}

func scanRootFile(rows interface{ Scan(...any) error }) (*RootFileMeta, error) {
	var m RootFileMeta
	var created, updated string
	err := rows.Scan(&m.Name, &m.Original, &m.Size, &m.ContentType, &m.URL, &created, &updated)
	if err != nil {
		return nil, err
	}
	m.CreatedAt = parseTime(created)
	m.UpdatedAt = parseTime(updated)
	return &m, nil
}

const rootFileColumns = `name, original_name, size, content_type, url, created_at, updated_at`

const namedFileColumns = `n.name, n.original_name, n.size, n.content_type, n.url, n.created_at, n.updated_at, n.bound_identifier, COALESCE(f.original_name, '')`

func scanNamedFile(rows interface{ Scan(...any) error }) (*RootFileMeta, error) {
	var m RootFileMeta
	var created, updated string
	err := rows.Scan(&m.Name, &m.Original, &m.Size, &m.ContentType, &m.URL, &created, &updated, &m.BoundIdentifier, &m.BoundOriginal)
	if err != nil {
		return nil, err
	}
	m.CreatedAt = parseTime(created)
	m.UpdatedAt = parseTime(updated)
	return &m, nil
}

func (s *sqlStore) ListRootFiles() ([]*RootFileMeta, error) {
	rows, err := s.db.Query(`SELECT ` + rootFileColumns + ` FROM root_files ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*RootFileMeta{}
	for rows.Next() {
		meta, err := scanRootFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, meta)
	}
	return out, rows.Err()
}

func (s *sqlStore) GetRootFile(name string) (*RootFileMeta, bool, error) {
	row := s.db.QueryRow(s.q(`SELECT `+rootFileColumns+` FROM root_files WHERE name = ?`), name)
	meta, err := scanRootFile(row)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	return meta, err == nil, err
}

func (s *sqlStore) DeleteRootFile(name string) error {
	_, err := s.db.Exec(s.q(`DELETE FROM root_files WHERE name = ?`), name)
	return err
}

func (s *sqlStore) AddPurgePending(p *PurgePending) error {
	query := `INSERT INTO purge_pending (url, path, kind, service, name, deleted_at, last_error)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	if s.dialect == "mysql" {
		query += ` ON DUPLICATE KEY UPDATE path = VALUES(path), kind = VALUES(kind),
			service = VALUES(service), name = VALUES(name),
			deleted_at = VALUES(deleted_at), last_error = VALUES(last_error)`
	} else {
		query += ` ON CONFLICT (url) DO UPDATE SET path = excluded.path, kind = excluded.kind,
			service = excluded.service, name = excluded.name,
			deleted_at = excluded.deleted_at, last_error = excluded.last_error`
	}
	_, err := s.db.Exec(s.q(query), p.URL, p.Path, p.Kind, p.Service, p.Name, fmtTime(p.DeletedAt), p.LastError)
	return err
}

func (s *sqlStore) ListPurgePending() ([]*PurgePending, error) {
	rows, err := s.db.Query(`SELECT url, path, kind, service, name, deleted_at, last_error FROM purge_pending ORDER BY deleted_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PurgePending{}
	for rows.Next() {
		var p PurgePending
		var deleted string
		if err := rows.Scan(&p.URL, &p.Path, &p.Kind, &p.Service, &p.Name, &deleted, &p.LastError); err != nil {
			return nil, err
		}
		p.DeletedAt = parseTime(deleted)
		out = append(out, &p)
	}
	return out, rows.Err()
}

func (s *sqlStore) DeletePurgePending(url string) error {
	_, err := s.db.Exec(s.q(`DELETE FROM purge_pending WHERE url = ?`), url)
	return err
}

func (s *sqlStore) Close() error { return s.db.Close() }

// mysqlDSN converts mysql://user:pass@host:port/db?params to the
// go-sql-driver/mysql DSN form.
func mysqlDSN(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	user := u.User.Username()
	pass, _ := u.User.Password()
	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":3306"
	}
	dsn := fmt.Sprintf("%s:%s@tcp(%s)%s", user, pass, host, u.Path)
	if u.RawQuery != "" {
		dsn += "?" + u.RawQuery
	}
	return dsn, nil
}

// openStore opens the metadata store selected by DATABASE_URL:
//
//	sqlite:///path/to.db   (default: <DATA_DIR>/cdn.db)
//	mysql://user:pass@host:3306/dbname
//	postgres://user:pass@host:5432/dbname
//
// When DATABASE_URL is unset and a legacy store.json exists in dataDir,
// it is imported once and renamed to store.json.imported.
func openStore(databaseURL, dataDir string) (Store, string, error) {
	var driver, dsn, dialect string
	legacyImport := false
	switch {
	case databaseURL == "":
		dialect, driver = "sqlite", "sqlite"
		dsn = filepath.Join(dataDir, "cdn.db")
		legacyImport = true
	case strings.HasPrefix(databaseURL, "sqlite://"):
		dialect, driver = "sqlite", "sqlite"
		dsn = strings.TrimPrefix(databaseURL, "sqlite://")
	case strings.HasPrefix(databaseURL, "sqlite:"):
		dialect, driver = "sqlite", "sqlite"
		dsn = strings.TrimPrefix(databaseURL, "sqlite:")
	case strings.HasPrefix(databaseURL, "mysql://"):
		dialect, driver = "mysql", "mysql"
		var err error
		dsn, err = mysqlDSN(databaseURL)
		if err != nil {
			return nil, "", err
		}
	case strings.HasPrefix(databaseURL, "postgres://"), strings.HasPrefix(databaseURL, "postgresql://"):
		dialect, driver = "postgres", "pgx"
		dsn = databaseURL
	default:
		return nil, "", fmt.Errorf("unsupported DATABASE_URL scheme")
	}
	if dialect == "sqlite" && dsn != ":memory:" {
		if dir := filepath.Dir(dsn); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, "", err
			}
		}
		dsn += "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, "", err
	}
	if dialect == "sqlite" {
		db.SetMaxOpenConns(1)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, "", err
	}
	store := &sqlStore{db: db, dialect: dialect}
	if err := store.migrate(); err != nil {
		db.Close()
		return nil, "", err
	}
	if legacyImport {
		if err := importLegacyJSON(store, filepath.Join(dataDir, "store.json")); err != nil {
			db.Close()
			return nil, "", err
		}
	}
	return store, dialect, nil
}

type legacyService struct {
	Name      string               `json:"name"`
	KeyHash   string               `json:"keyHash,omitempty"`
	Files     map[string]*FileMeta `json:"files"`
	CreatedAt time.Time            `json:"createdAt"`
}

func importLegacyJSON(store Store, path string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var legacy struct {
		Services map[string]*legacyService `json:"services"`
	}
	if err := json.Unmarshal(b, &legacy); err != nil {
		return fmt.Errorf("legacy store.json: %w", err)
	}
	for name, svc := range legacy.Services {
		if err := store.CreateService(name, svc.KeyHash, svc.CreatedAt); err != nil && err != ErrExists {
			return err
		}
		for _, meta := range svc.Files {
			if err := store.InsertFile(name, meta); err != nil {
				return err
			}
		}
	}
	if err := os.Rename(path, path+".imported"); err != nil {
		return err
	}
	log.Printf("imported legacy store.json (%d services)", len(legacy.Services))
	return nil
}
