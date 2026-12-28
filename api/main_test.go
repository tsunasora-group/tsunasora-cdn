package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	store, _, err := openStore("sqlite://"+filepath.Join(t.TempDir(), "test.db"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	// B2 points at a local stub via endpoint override is not possible (https),
	// so upload tests use a fake by swapping client transport.
	b2 := &B2{keyID: "k", appKey: "s", bucket: "b", endpoint: "example.invalid", region: "us-west-004",
		client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: http.NoBody, Header: make(http.Header)}, nil
		})}}
	srv := &Server{store: store, b2: b2, adminKey: "admin-test-key", cdnBase: "https://cdn.tsunasora.com"}
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	return srv, ts
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestServiceAndUploadFlow(t *testing.T) {
	_, ts := testServer(t)

	// unauthenticated create fails
	resp, _ := http.Post(ts.URL+"/api/key/services", "application/json", bytes.NewReader([]byte(`{"name":"demo"}`)))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth create: %d", resp.StatusCode)
	}

	// admin creates service
	req, _ := http.NewRequest("POST", ts.URL+"/api/key/services", bytes.NewReader([]byte(`{"name":"demo"}`)))
	req.Header.Set("Authorization", "Bearer admin-test-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %v %d", err, resp.StatusCode)
	}
	var created struct {
		Name   string `json:"name"`
		APIKey string `json:"apiKey"`
	}
	json.NewDecoder(resp.Body).Decode(&created)
	if created.APIKey == "" {
		t.Fatal("no api key")
	}

	// service key uploads a file
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "hello.txt")
	fw.Write([]byte("hello cdn"))
	mw.Close()
	req, _ = http.NewRequest("POST", ts.URL+"/api/key/services/demo/files", &buf)
	req.Header.Set("Authorization", "Bearer "+created.APIKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload: %v %d", err, resp.StatusCode)
	}
	var meta FileMeta
	json.NewDecoder(resp.Body).Decode(&meta)
	if len(meta.Identifier) != 64 || meta.URL != "https://cdn.tsunasora.com/demo/"+meta.Identifier+".txt" {
		t.Fatalf("bad meta: %+v", meta)
	}

	// gated browser path lists files with forwarded user header
	req, _ = http.NewRequest("GET", ts.URL+"/api/services/demo/files", nil)
	req.Header.Set("X-Auth-Request-User", "user1")
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gated list: %d", resp.StatusCode)
	}

	// disallowed extension
	req, _ = http.NewRequest("POST", ts.URL+"/api/key/services/demo/files?filename=evil.exe", bytes.NewReader([]byte("x")))
	req.Header.Set("Authorization", "Bearer "+created.APIKey)
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("ext check: %d", resp.StatusCode)
	}

	// delete
	req, _ = http.NewRequest("DELETE", ts.URL+"/api/key/services/demo/files/"+meta.Identifier, nil)
	req.Header.Set("Authorization", "Bearer "+created.APIKey)
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
}

func TestBucketFiles(t *testing.T) {
	store, _, err := openStore("sqlite://"+filepath.Join(t.TempDir(), "test.db"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	page1 := `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<IsTruncated>true</IsTruncated><NextContinuationToken>tok+en/=</NextContinuationToken>
<Contents><Key>index.html</Key><Size>100</Size><LastModified>2026-12-27T00:00:00.000Z</LastModified></Contents>
<Contents><Key>demo/0123456789abcdef.txt</Key><Size>9</Size><LastModified>2026-12-27T01:00:00.000Z</LastModified></Contents>
</ListBucketResult>`
	page2 := `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<IsTruncated>false</IsTruncated>
<Contents><Key>_next/static/chunks/app.js</Key><Size>50</Size><LastModified>2026-12-27T02:00:00.000Z</LastModified></Contents>
<Contents><Key>stray.bin</Key><Size>7</Size><LastModified>2026-12-27T03:00:00.000Z</LastModified></Contents>
</ListBucketResult>`
	var gotToken string
	b2 := &B2{keyID: "k", appKey: "s", bucket: "b", endpoint: "example.invalid", region: "us-west-004",
		client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := page1
			if tok := r.URL.Query().Get("continuation-token"); tok != "" {
				gotToken = tok
				body = page2
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)),
				Header: make(http.Header)}, nil
		})}}
	srv := &Server{store: store, b2: b2, adminKey: "admin-test-key", cdnBase: "https://cdn.tsunasora.com"}
	if err := store.CreateService("demo", hashKey("demo-key"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertFile("demo", &FileMeta{
		Identifier: "0123456789abcdef", Ext: ".txt", Original: "hello.txt",
		CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.routes())
	defer ts.Close()

	get := func(path, bearer string) (int, map[string]any) {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var data map[string]any
		json.NewDecoder(resp.Body).Decode(&data)
		return resp.StatusCode, data
	}

	if code, _ := get("/api/key/bucket/files", ""); code != http.StatusUnauthorized {
		t.Fatalf("unauth bucket: %d", code)
	}
	if code, _ := get("/api/key/bucket/files", "demo-key"); code != http.StatusForbidden {
		t.Fatalf("service key bucket: %d", code)
	}
	code, data := get("/api/key/bucket/files", "admin-test-key")
	if code != http.StatusOK {
		t.Fatalf("admin bucket: %d", code)
	}
	if gotToken != "tok+en/=" {
		t.Fatalf("continuation token not passed through: %q", gotToken)
	}
	files, _ := data["files"].([]any)
	if len(files) != 4 || data["count"] != float64(4) || data["totalSize"] != float64(166) {
		t.Fatalf("bad bucket data: %v", data)
	}
	status := map[string]string{}
	for _, f := range files {
		m := f.(map[string]any)
		status[m["name"].(string)] = m["status"].(string)
		if m["url"] != "https://cdn.tsunasora.com/"+m["name"].(string) {
			t.Fatalf("bad url: %v", m)
		}
	}
	want := map[string]string{
		"index.html": "reserved", "_next/static/chunks/app.js": "reserved",
		"demo/0123456789abcdef.txt": "registered", "stray.bin": "unregistered",
	}
	for name, st := range want {
		if status[name] != st {
			t.Fatalf("%s: got %s want %s", name, status[name], st)
		}
	}

	// gated browser path works with forwarded user header
	req, _ := http.NewRequest("GET", ts.URL+"/api/bucket/files", nil)
	req.Header.Set("X-Auth-Request-User", "user1")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gated bucket: %d", resp.StatusCode)
	}
}

func TestRootFiles(t *testing.T) {
	srv, ts := testServer(t)
	if err := srv.store.CreateService("demo", hashKey("demo-key"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	do := func(method, path, bearer string, body io.Reader, ct string) (int, map[string]any) {
		req, _ := http.NewRequest(method, ts.URL+path, body)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var data map[string]any
		json.NewDecoder(resp.Body).Decode(&data)
		return resp.StatusCode, data
	}

	// unauthenticated and per-service keys are rejected
	if code, _ := do("GET", "/api/key/root/files", "", nil, ""); code != http.StatusUnauthorized {
		t.Fatalf("unauth root list: %d", code)
	}
	if code, _ := do("POST", "/api/key/root/files?filename=logo.png", "demo-key",
		strings.NewReader("x"), "image/png"); code != http.StatusForbidden {
		t.Fatalf("service key root upload: %d", code)
	}
	if code, _ := do("DELETE", "/api/key/root/files/logo.png", "demo-key", nil, ""); code != http.StatusForbidden {
		t.Fatalf("service key root delete: %d", code)
	}

	// admin uploads with explicit name, then overwrites
	code, data := do("POST", "/api/key/root/files?filename=upload.bin&name=logo.png",
		"admin-test-key", strings.NewReader("png-bytes"), "image/png")
	if code != http.StatusCreated || data["name"] != "logo.png" ||
		data["url"] != "https://cdn.tsunasora.com/logo.png" {
		t.Fatalf("root upload: %d %v", code, data)
	}
	code, _ = do("POST", "/api/key/root/files?filename=logo.png",
		"admin-test-key", strings.NewReader("new-bytes"), "image/png")
	if code != http.StatusOK {
		t.Fatalf("root overwrite: %d", code)
	}

	// validation: traversal, disallowed extension, slash
	for _, name := range []string{"../evil.txt", "evil.exe", "a/b.txt", ".hidden.txt"} {
		code, _ = do("POST", "/api/key/root/files?filename=x&name="+name,
			"admin-test-key", strings.NewReader("x"), "text/plain")
		if code != http.StatusBadRequest {
			t.Fatalf("invalid root name %q: %d", name, code)
		}
	}

	// list shows the file; gated path works
	code, data = do("GET", "/api/key/root/files", "admin-test-key", nil, "")
	files, _ := data["files"].([]any)
	if code != http.StatusOK || len(files) != 1 {
		t.Fatalf("root list: %d %v", code, data)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/api/root/files", nil)
	req.Header.Set("X-Auth-Request-User", "user1")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gated root list: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// delete, then 404 on second delete
	if code, _ := do("DELETE", "/api/key/root/files/logo.png", "admin-test-key", nil, ""); code != http.StatusOK {
		t.Fatalf("root delete: %d", code)
	}
	if code, _ := do("DELETE", "/api/key/root/files/logo.png", "admin-test-key", nil, ""); code != http.StatusNotFound {
		t.Fatalf("root delete again: %d", code)
	}
}

func TestNamedFiles(t *testing.T) {
	srv, ts := testServer(t)
	if err := srv.store.CreateService("demo", hashKey("demo-key"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateService("other", hashKey("other-key"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	do := func(method, path, bearer, body string) (int, map[string]any) {
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rdr)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var data map[string]any
		json.NewDecoder(resp.Body).Decode(&data)
		return resp.StatusCode, data
	}
	// own service key can upload named file
	code, data := do("POST", "/api/key/services/demo/named-files?filename=logo.png", "demo-key", "png")
	if code != http.StatusCreated || data["url"] != "https://cdn.tsunasora.com/demo/logo.png" {
		t.Fatalf("named upload: %d %v", code, data)
	}
	// other service key cannot
	if code, _ := do("POST", "/api/key/services/demo/named-files?filename=x.png", "other-key", "x"); code != http.StatusForbidden {
		t.Fatalf("other service named upload: %d", code)
	}
	// 64-hex name rejected (would collide with hash identifiers)
	hashName := strings.Repeat("a", 64) + ".txt"
	if code, _ := do("POST", "/api/key/services/demo/named-files?filename="+hashName, "demo-key", "x"); code != http.StatusBadRequest {
		t.Fatalf("hash-like named upload: %d", code)
	}
	// list and delete
	code, data = do("GET", "/api/key/services/demo/named-files", "demo-key", "")
	if files, _ := data["files"].([]any); code != http.StatusOK || len(files) != 1 {
		t.Fatalf("named list: %d %v", code, data)
	}
	if code, _ := do("DELETE", "/api/key/services/demo/named-files/logo.png", "demo-key", ""); code != http.StatusOK {
		t.Fatalf("named delete: %d", code)
	}
}

func TestBindNamedFile(t *testing.T) {
	_, ts := testServer(t)
	do := func(method, path, token, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	_, svc := do("POST", "/api/key/services", "admin-test-key", `{"name":"frex"}`)
	key, _ := svc["apiKey"].(string)
	_, svc2 := do("POST", "/api/key/services", "admin-test-key", `{"name":"other"}`)
	otherKey, _ := svc2["apiKey"].(string)

	// Upload a hash file via raw body.
	req, _ := http.NewRequest("POST", ts.URL+"/api/key/services/frex/files?filename=logo.png", strings.NewReader("PNGDATA"))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&meta)
	resp.Body.Close()
	identifier, _ := meta["identifier"].(string)
	if len(identifier) != 64 {
		t.Fatalf("identifier = %q", identifier)
	}

	// Unauthenticated and other-service key are rejected.
	if code, _ := do("POST", "/api/key/services/frex/named-files/bind", "", `{"name":"logo.png","identifier":"`+identifier+`"}`); code != 401 {
		t.Fatalf("unauth bind = %d", code)
	}
	if code, _ := do("POST", "/api/key/services/frex/named-files/bind", otherKey, `{"name":"logo.png","identifier":"`+identifier+`"}`); code != 403 {
		t.Fatalf("other service bind = %d", code)
	}
	// Extension mismatch and unknown identifier.
	if code, _ := do("POST", "/api/key/services/frex/named-files/bind", key, `{"name":"logo.txt","identifier":"`+identifier+`"}`); code != 400 {
		t.Fatalf("ext mismatch = %d", code)
	}
	if code, _ := do("POST", "/api/key/services/frex/named-files/bind", key, `{"name":"logo.png","identifier":"`+strings.Repeat("0", 64)+`"}`); code != 404 {
		t.Fatalf("unknown identifier = %d", code)
	}
	// Bind succeeds and list shows bound info.
	code, bound := do("POST", "/api/key/services/frex/named-files/bind", key, `{"name":"logo.png","identifier":"`+identifier+`"}`)
	if code != 201 || bound["boundIdentifier"] != identifier || bound["boundOriginalName"] != "logo.png" {
		t.Fatalf("bind = %d %+v", code, bound)
	}
	// Deleting the bound hash file conflicts.
	if code, _ := do("DELETE", "/api/key/services/frex/files/"+identifier, key, ""); code != 409 {
		t.Fatalf("delete bound file = %d", code)
	}
	// Delete binding, then hash file can be deleted.
	if code, _ := do("DELETE", "/api/key/services/frex/named-files/logo.png", key, ""); code != 200 {
		t.Fatalf("delete binding = %d", code)
	}
	if code, _ := do("DELETE", "/api/key/services/frex/files/"+identifier, key, ""); code != 200 {
		t.Fatalf("delete file after unbind = %d", code)
	}
}

func TestPurge(t *testing.T) {
	srv, ts := testServer(t)
	do := func(token, body string) int {
		req, _ := http.NewRequest("POST", ts.URL+"/api/key/purge", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	// Token not configured: clear 503 for admin, 401 unauthenticated.
	if code := do("", `{"urls":["https://cdn.tsunasora.com/logo.png"]}`); code != 401 {
		t.Fatalf("unauth purge = %d", code)
	}
	if code := do("admin-test-key", `{"urls":["https://cdn.tsunasora.com/logo.png"]}`); code != 503 {
		t.Fatalf("unconfigured purge = %d", code)
	}
	// Mock Cloudflare endpoint.
	var gotPath, gotAuth string
	cf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer cf.Close()
	srv.cfToken = "cf-test-token"
	srv.cfZoneID = "zone123"
	srv.cfAPI = cf.URL
	if code := do("admin-test-key", `{"urls":["https://example.com/x.png"]}`); code != 400 {
		t.Fatalf("foreign url purge = %d", code)
	}
	if code := do("admin-test-key", `{"urls":["https://cdn.tsunasora.com/logo.png"]}`); code != 200 {
		t.Fatalf("purge = %d", code)
	}
	if gotPath != "/zones/zone123/purge_cache" || gotAuth != "Bearer cf-test-token" {
		t.Fatalf("cf call path=%q auth=%q", gotPath, gotAuth)
	}
}

func TestPurgePendingAfterDelete(t *testing.T) {
	srv, ts := testServer(t)
	admin := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin-test-key")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, _ := admin("POST", "/api/key/services", `{"name":"demo"}`); code != 201 {
		t.Fatalf("create service = %d", code)
	}
	// Upload then delete with no CF token: purge unconfirmed -> pending.
	req, _ := http.NewRequest("POST", ts.URL+"/api/key/services/demo/files?filename=a.txt", strings.NewReader("hello"))
	req.Header.Set("Authorization", "Bearer admin-test-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("upload = %v %d", err, resp.StatusCode)
	}
	var meta FileMeta
	json.NewDecoder(resp.Body).Decode(&meta)
	resp.Body.Close()
	code, del := admin("DELETE", "/api/key/services/demo/files/"+meta.Identifier, "")
	if code != 200 || del["purgePending"] != true {
		t.Fatalf("delete = %d %+v", code, del)
	}
	code, list := admin("GET", "/api/key/purge-pending", "")
	items, _ := list["items"].([]any)
	if code != 200 || len(items) != 1 {
		t.Fatalf("pending list = %d %+v", code, list)
	}
	// Retry without token: 503, entry remains.
	if code, _ := admin("POST", "/api/key/purge-pending/retry", `{}`); code != 503 {
		t.Fatalf("retry unconfigured = %d", code)
	}
	if _, list := admin("GET", "/api/key/purge-pending", ""); len(list["items"].([]any)) != 1 {
		t.Fatalf("pending after failed retry = %+v", list)
	}
	// Force delete removes it completely.
	body, _ := json.Marshal(map[string]any{"urls": []string{meta.URL}})
	if code, _ := admin("POST", "/api/key/purge-pending/force-delete", string(body)); code != 200 {
		t.Fatalf("force delete = %d", code)
	}
	if _, list := admin("GET", "/api/key/purge-pending", ""); len(list["items"].([]any)) != 0 {
		t.Fatalf("pending after force delete = %+v", list)
	}
	// With CF configured, delete purges and records no pending.
	cf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer cf.Close()
	srv.cfToken, srv.cfZoneID, srv.cfAPI = "tok", "zone", cf.URL
	req, _ = http.NewRequest("POST", ts.URL+"/api/key/services/demo/files?filename=b.txt", strings.NewReader("world"))
	req.Header.Set("Authorization", "Bearer admin-test-key")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("upload2 = %v %d", err, resp.StatusCode)
	}
	json.NewDecoder(resp.Body).Decode(&meta)
	resp.Body.Close()
	code, del = admin("DELETE", "/api/key/services/demo/files/"+meta.Identifier, "")
	if code != 200 || del["purgePending"] != false {
		t.Fatalf("delete with purge = %d %+v", code, del)
	}
	if _, list := admin("GET", "/api/key/purge-pending", ""); len(list["items"].([]any)) != 0 {
		t.Fatalf("pending after confirmed purge = %+v", list)
	}
}
