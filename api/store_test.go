package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteStoreRoundtrip(t *testing.T) {
	store, dialect, err := openStore("sqlite://"+filepath.Join(t.TempDir(), "t.db"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if dialect != "sqlite" {
		t.Fatalf("dialect %s", dialect)
	}
	if err := store.CreateService("demo", hashKey("k1"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateService("demo", hashKey("k2"), time.Now().UTC()); err != ErrExists {
		t.Fatalf("duplicate: %v", err)
	}
	if name, ok, _ := store.FindServiceByKeyHash(hashKey("k1")); !ok || name != "demo" {
		t.Fatalf("find by key: %s %v", name, ok)
	}
	meta := &FileMeta{Identifier: "0123456789abcdef", Ext: ".txt", Original: "a.txt",
		Size: 3, ContentType: "text/plain", URL: "https://cdn.example/demo/0123456789abcdef.txt",
		CreatedAt: time.Now().UTC()}
	if err := store.InsertFile("demo", meta); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateOriginalName("demo", meta.Identifier, "b.txt"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.GetFile("demo", meta.Identifier)
	if err != nil || !ok || got.Original != "b.txt" {
		t.Fatalf("get file: %+v %v %v", got, ok, err)
	}
	services, err := store.ListServices()
	if err != nil || len(services) != 1 || services[0].FileCount != 1 {
		t.Fatalf("list services: %+v %v", services, err)
	}
	if err := store.SetKeyHash("missing", "x"); err != ErrNotFound {
		t.Fatalf("reissue missing: %v", err)
	}
	if err := store.DeleteFile("demo", meta.Identifier); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := store.GetFile("demo", meta.Identifier); ok {
		t.Fatal("file still exists after delete")
	}
}

func TestLegacyJSONImport(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"services":{"test":{"name":"test","keyHash":"abc","files":{},` +
		`"createdAt":"2026-12-27T16:08:38Z"}}}`
	if err := os.WriteFile(filepath.Join(dir, "store.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	store, _, err := openStore("", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if ok, _ := store.ServiceExists("test"); !ok {
		t.Fatal("legacy service not imported")
	}
	if _, err := os.Stat(filepath.Join(dir, "store.json.imported")); err != nil {
		t.Fatalf("legacy file not renamed: %v", err)
	}
}

func TestDialectHelpers(t *testing.T) {
	dsn, err := mysqlDSN("mysql://user:p%40ss@db.example:3307/cdn?tls=skip-verify")
	if err != nil {
		t.Fatal(err)
	}
	if dsn != "user:p@ss@tcp(db.example:3307)/cdn?tls=skip-verify" {
		t.Fatalf("mysql dsn: %s", dsn)
	}
	pg := &sqlStore{dialect: "postgres"}
	if got := pg.q("SELECT ? , ?"); got != "SELECT $1 , $2" {
		t.Fatalf("postgres placeholders: %s", got)
	}
	if _, _, err := openStore("oracle://x", t.TempDir()); err == nil {
		t.Fatal("unsupported scheme accepted")
	}
}
