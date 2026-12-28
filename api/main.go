// tsunasora cdn API: service registration and content-hash file upload to B2.
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const maxUpload = 100 << 20 // 100MB

var allowedExt = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
	".svg": "image/svg+xml", ".ico": "image/x-icon",
	".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8",
	".mjs": "text/javascript; charset=utf-8", ".json": "application/json",
	".html": "text/html; charset=utf-8", ".txt": "text/plain; charset=utf-8",
	".md": "text/markdown; charset=utf-8", ".xml": "application/xml",
	".pdf": "application/pdf", ".woff": "font/woff", ".woff2": "font/woff2",
	".ttf": "font/ttf", ".otf": "font/otf",
	".mp3": "audio/mpeg", ".ogg": "audio/ogg", ".wav": "audio/wav",
	".mp4": "video/mp4", ".webm": "video/webm",
	".zip": "application/zip", ".gz": "application/gzip",
	".wasm": "application/wasm",
}

var serviceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

type FileMeta struct {
	Identifier  string    `json:"identifier"`
	Ext         string    `json:"ext"`
	Original    string    `json:"originalName"`
	Size        int64     `json:"size"`
	ContentType string    `json:"contentType"`
	URL         string    `json:"url"`
	CreatedAt   time.Time `json:"createdAt"`
}

// RootFileMeta is a file stored at the bucket root with an explicit
// filename, shared by all services (e.g. logo.png, favicon.ico).
type RootFileMeta struct {
	Name        string    `json:"name"`
	Original    string    `json:"originalName"`
	Size        int64     `json:"size"`
	ContentType string    `json:"contentType"`
	URL         string    `json:"url"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	// BoundIdentifier is set when a named file binds to a hash file.
	BoundIdentifier string `json:"boundIdentifier,omitempty"`
	BoundOriginal   string `json:"boundOriginalName,omitempty"`
}

type Server struct {
	store    Store
	b2       *B2
	adminKey string
	cdnBase  string
	cfToken  string
	cfZoneID string
	cfAPI    string // base URL, overridable in tests
}

func hashKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

func newAPIKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "cdn_" + hex.EncodeToString(b), nil
}

// authKind: "admin" (admin key or gated browser), "service" (per-service key)
func (s *Server) auth(r *http.Request, gated bool) (kind, service string) {
	if gated {
		// Path is only reachable through the forward-auth ingress,
		// which overwrites these headers.
		if r.Header.Get("X-Auth-Request-User") != "" || r.Header.Get("X-Auth-Request-Email") != "" {
			return "admin", ""
		}
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" || tok == r.Header.Get("Authorization") {
		return "", ""
	}
	if s.adminKey != "" && hmac.Equal([]byte(hashKey(tok)), []byte(hashKey(s.adminKey))) {
		return "admin", ""
	}
	if name, ok, err := s.store.FindServiceByKeyHash(hashKey(tok)); err == nil && ok {
		return "service", name
	}
	return "", ""
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) handleCreateService(w http.ResponseWriter, r *http.Request, gated bool) {
	kind, _ := s.auth(r, gated)
	if kind != "admin" {
		writeErr(w, http.StatusUnauthorized, "管理者認証が必要です")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "JSONが不正です")
		return
	}
	name := strings.ToLower(strings.TrimSpace(body.Name))
	if !serviceNameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "サービス名は英小文字・数字・ハイフンで指定してください")
		return
	}
	key, err := newAPIKey()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "キー生成に失敗しました")
		return
	}
	err = s.store.CreateService(name, hashKey(key), time.Now().UTC())
	if err == ErrExists {
		writeErr(w, http.StatusConflict, "同名のサービスが既にあります")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"name": name, "apiKey": key})
}

func (s *Server) handleListServices(w http.ResponseWriter, r *http.Request, gated bool) {
	kind, svcName := s.auth(r, gated)
	if kind == "" {
		writeErr(w, http.StatusUnauthorized, "認証が必要です")
		return
	}
	services, err := s.store.ListServices()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	out := []ServiceSummary{}
	for _, svc := range services {
		if kind == "service" && svc.Name != svcName {
			continue
		}
		out = append(out, svc)
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": out})
}

func (s *Server) handleReissueKey(w http.ResponseWriter, r *http.Request, gated bool, service string) {
	kind, _ := s.auth(r, gated)
	if kind != "admin" {
		writeErr(w, http.StatusUnauthorized, "管理者認証が必要です")
		return
	}
	key, err := newAPIKey()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "キー生成に失敗しました")
		return
	}
	err = s.store.SetKeyHash(service, hashKey(key))
	if err == ErrNotFound {
		writeErr(w, http.StatusNotFound, "サービスが見つかりません")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": service, "apiKey": key})
}

func (s *Server) authorizeService(w http.ResponseWriter, r *http.Request, gated bool, service string) bool {
	kind, svcName := s.auth(r, gated)
	if kind == "" {
		writeErr(w, http.StatusUnauthorized, "認証が必要です")
		return false
	}
	if kind == "service" && svcName != service {
		writeErr(w, http.StatusForbidden, "このサービスへの権限がありません")
		return false
	}
	return true
}

// readUpload parses a multipart or raw-body upload. It returns the data,
// the uploaded filename, and an optional explicit name (multipart field
// "name" or ?name= query) used by root-file uploads.
func readUpload(w http.ResponseWriter, r *http.Request) (data []byte, filename, explicitName string, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+(1<<20))
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeErr(w, http.StatusBadRequest, "アップロードの解析に失敗しました（上限100MB）")
			return nil, "", "", false
		}
		f, hdr, err := r.FormFile("file")
		if err != nil {
			writeErr(w, http.StatusBadRequest, "file フィールドが必要です")
			return nil, "", "", false
		}
		defer f.Close()
		filename = hdr.Filename
		explicitName = r.FormValue("name")
		data, err = io.ReadAll(io.LimitReader(f, maxUpload+1))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "ファイルの読み取りに失敗しました")
			return nil, "", "", false
		}
	} else {
		filename = r.URL.Query().Get("filename")
		explicitName = r.URL.Query().Get("name")
		var err error
		data, err = io.ReadAll(io.LimitReader(r.Body, maxUpload+1))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "ファイルの読み取りに失敗しました")
			return nil, "", "", false
		}
	}
	if len(data) == 0 {
		writeErr(w, http.StatusBadRequest, "ファイルが空です")
		return nil, "", "", false
	}
	if len(data) > maxUpload {
		writeErr(w, http.StatusRequestEntityTooLarge, "ファイルサイズ上限は100MBです")
		return nil, "", "", false
	}
	return data, filename, explicitName, true
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request, gated bool, service string) {
	if !s.authorizeService(w, r, gated, service) {
		return
	}
	data, filename, _, ok := readUpload(w, r)
	if !ok {
		return
	}
	ext := strings.ToLower(filepath.Ext(filename))
	contentType, ok := allowedExt[ext]
	if !ok {
		writeErr(w, http.StatusUnsupportedMediaType, fmt.Sprintf("拡張子 %s は許可されていません", ext))
		return
	}
	sum := sha256.Sum256(data)
	identifier := hex.EncodeToString(sum[:])
	key := service + "/" + identifier + ext
	url := s.cdnBase + "/" + key

	exists, err := s.store.ServiceExists(service)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "サービスが見つかりません")
		return
	}
	if meta, dup, err := s.store.GetFile(service, identifier); err == nil && dup && meta.Ext == ext {
		// Same content: skip the B2 write, but keep the latest original name.
		meta.Original = filepath.Base(filename)
		if err := s.store.UpdateOriginalName(service, identifier, meta.Original); err != nil {
			writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
			return
		}
		writeJSON(w, http.StatusOK, meta)
		return
	}

	if err := s.b2.Put(r.Context(), key, data, contentType); err != nil {
		log.Printf("b2 put %s: %v", key, err)
		writeErr(w, http.StatusBadGateway, "ストレージへの保存に失敗しました")
		return
	}
	meta := &FileMeta{
		Identifier: identifier, Ext: ext, Original: filepath.Base(filename),
		Size: int64(len(data)), ContentType: contentType, URL: url,
		CreatedAt: time.Now().UTC(),
	}
	if err := s.store.InsertFile(service, meta); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	writeJSON(w, http.StatusCreated, meta)
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request, gated bool, service string) {
	if !s.authorizeService(w, r, gated, service) {
		return
	}
	exists, err := s.store.ServiceExists(service)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "サービスが見つかりません")
		return
	}
	files, err := s.store.ListFiles(service)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request, gated bool, service, identifier string) {
	if !s.authorizeService(w, r, gated, service) {
		return
	}
	exists, err := s.store.ServiceExists(service)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "サービスが見つかりません")
		return
	}
	meta, ok, err := s.store.GetFile(service, identifier)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "ファイルが見つかりません")
		return
	}
	if n, err := s.store.CountBindings(service, identifier); err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	} else if n > 0 {
		writeErr(w, http.StatusConflict, "このファイルは名前指定ファイルにバインドされているため削除できません。先にバインドを解除してください")
		return
	}
	key := service + "/" + identifier + meta.Ext

	if err := s.b2.Delete(r.Context(), key); err != nil {
		log.Printf("b2 delete %s: %v", key, err)
		writeErr(w, http.StatusBadGateway, "ストレージからの削除に失敗しました")
		return
	}
	if err := s.store.DeleteFile(service, identifier); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	pending := s.deleteWithPurge(r.Context(), "file", service, meta.Original, key)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "purgePending": pending})
}

// Root files live at the bucket root with an explicit filename and are
// shared by all services (logo.png, favicon.ico, ...). Admin/gated only;
// per-service keys are rejected.
var rootNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

var hashNameRe = regexp.MustCompile(`^[0-9a-f]{64}\.[a-z0-9]+$`)

func validRootName(name string) (string, bool) {
	if name == "" || len(name) > 128 || strings.Contains(name, "..") ||
		strings.ContainsAny(name, "/\\") || !rootNameRe.MatchString(name) ||
		hashNameRe.MatchString(strings.ToLower(name)) {
		return "", false
	}
	ext := strings.ToLower(filepath.Ext(name))
	contentType, ok := allowedExt[ext]
	return contentType, ok
}

func (s *Server) authorizeAdmin(w http.ResponseWriter, r *http.Request, gated bool) bool {
	kind, _ := s.auth(r, gated)
	if kind == "" {
		writeErr(w, http.StatusUnauthorized, "認証が必要です")
		return false
	}
	if kind != "admin" {
		writeErr(w, http.StatusForbidden, "ルートファイルの操作は管理者のみ行えます")
		return false
	}
	return true
}

func (s *Server) handleUploadRootFile(w http.ResponseWriter, r *http.Request, gated bool) {
	if !s.authorizeAdmin(w, r, gated) {
		return
	}
	data, filename, explicitName, ok := readUpload(w, r)
	if !ok {
		return
	}
	name := explicitName
	if name == "" {
		name = filepath.Base(filename)
	}
	contentType, valid := validRootName(name)
	if !valid {
		writeErr(w, http.StatusBadRequest, "ファイル名が不正か、拡張子が許可されていません")
		return
	}
	existing, existed, err := s.store.GetRootFile(name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	if err := s.b2.PutMutable(r.Context(), name, data, contentType); err != nil {
		log.Printf("b2 put root %s: %v", name, err)
		writeErr(w, http.StatusBadGateway, "ストレージへの保存に失敗しました")
		return
	}
	now := time.Now().UTC()
	meta := &RootFileMeta{
		Name: name, Original: filepath.Base(filename), Size: int64(len(data)),
		ContentType: contentType, URL: s.cdnBase + "/" + name,
		CreatedAt: now, UpdatedAt: now,
	}
	if existed {
		meta.CreatedAt = existing.CreatedAt
	}
	if err := s.store.UpsertRootFile(meta); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	s.autoPurge(r.Context(), meta.URL)
	code := http.StatusCreated
	if existed {
		code = http.StatusOK
	}
	writeJSON(w, code, meta)
}

func (s *Server) handleListRootFiles(w http.ResponseWriter, r *http.Request, gated bool) {
	if !s.authorizeAdmin(w, r, gated) {
		return
	}
	files, err := s.store.ListRootFiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

func (s *Server) handleDeleteRootFile(w http.ResponseWriter, r *http.Request, gated bool, name string) {
	if !s.authorizeAdmin(w, r, gated) {
		return
	}
	if _, valid := validRootName(name); !valid {
		writeErr(w, http.StatusBadRequest, "ファイル名が不正です")
		return
	}
	if _, ok, err := s.store.GetRootFile(name); err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	} else if !ok {
		writeErr(w, http.StatusNotFound, "ファイルが見つかりません")
		return
	}
	if err := s.b2.Delete(r.Context(), name); err != nil {
		log.Printf("b2 delete root %s: %v", name, err)
		writeErr(w, http.StatusBadGateway, "ストレージからの削除に失敗しました")
		return
	}
	if err := s.store.DeleteRootFile(name); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	pending := s.deleteWithPurge(r.Context(), "root", "", name, name)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "purgePending": pending})
}

// Named files live inside a service with an explicit filename
// (<service>/logo.png), independent of content hash. Mutable cache.
func (s *Server) handleUploadNamedFile(w http.ResponseWriter, r *http.Request, gated bool, service string) {
	if !s.authorizeService(w, r, gated, service) {
		return
	}
	data, filename, explicitName, ok := readUpload(w, r)
	if !ok {
		return
	}
	name := explicitName
	if name == "" {
		name = filepath.Base(filename)
	}
	contentType, valid := validRootName(name)
	if !valid {
		writeErr(w, http.StatusBadRequest, "ファイル名が不正か、拡張子が許可されていません")
		return
	}
	exists, err := s.store.ServiceExists(service)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "サービスが見つかりません")
		return
	}
	existing, existed, err := s.store.GetNamedFile(service, name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	key := service + "/" + name
	if err := s.b2.PutMutable(r.Context(), key, data, contentType); err != nil {
		log.Printf("b2 put named %s: %v", key, err)
		writeErr(w, http.StatusBadGateway, "ストレージへの保存に失敗しました")
		return
	}
	now := time.Now().UTC()
	meta := &RootFileMeta{
		Name: name, Original: filepath.Base(filename), Size: int64(len(data)),
		ContentType: contentType, URL: s.cdnBase + "/" + key,
		CreatedAt: now, UpdatedAt: now,
	}
	if existed {
		meta.CreatedAt = existing.CreatedAt
	}
	if err := s.store.UpsertNamedFile(service, meta); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	s.autoPurge(r.Context(), meta.URL)
	code := http.StatusCreated
	if existed {
		code = http.StatusOK
	}
	writeJSON(w, code, meta)
}

func (s *Server) handleListNamedFiles(w http.ResponseWriter, r *http.Request, gated bool, service string) {
	if !s.authorizeService(w, r, gated, service) {
		return
	}
	files, err := s.store.ListNamedFiles(service)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

func (s *Server) handleDeleteNamedFile(w http.ResponseWriter, r *http.Request, gated bool, service, name string) {
	if !s.authorizeService(w, r, gated, service) {
		return
	}
	if _, valid := validRootName(name); !valid {
		writeErr(w, http.StatusBadRequest, "ファイル名が不正です")
		return
	}
	if _, ok, err := s.store.GetNamedFile(service, name); err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	} else if !ok {
		writeErr(w, http.StatusNotFound, "ファイルが見つかりません")
		return
	}
	if err := s.b2.Delete(r.Context(), service+"/"+name); err != nil {
		log.Printf("b2 delete named %s/%s: %v", service, name, err)
		writeErr(w, http.StatusBadGateway, "ストレージからの削除に失敗しました")
		return
	}
	if err := s.store.DeleteNamedFile(service, name); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	pending := s.deleteWithPurge(r.Context(), "named", service, name, service+"/"+name)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "purgePending": pending})
}

// handleBindNamedFile binds a named file to an existing hash file in the
// same service: B2 object copy at <service>/<name>, metadata records the
// bound identifier. Rebinding overwrites the copy.
func (s *Server) handleBindNamedFile(w http.ResponseWriter, r *http.Request, gated bool, service string) {
	if !s.authorizeService(w, r, gated, service) {
		return
	}
	var body struct {
		Name       string `json:"name"`
		Identifier string `json:"identifier"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "JSONが不正です")
		return
	}
	name := strings.TrimSpace(body.Name)
	contentType, valid := validRootName(name)
	if !valid {
		writeErr(w, http.StatusBadRequest, "指定名が不正か、拡張子が許可されていません")
		return
	}
	exists, err := s.store.ServiceExists(service)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "サービスが見つかりません")
		return
	}
	target, ok, err := s.store.GetFile(service, strings.TrimSpace(body.Identifier))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "対象ファイルが見つかりません")
		return
	}
	if strings.ToLower(filepath.Ext(name)) != target.Ext {
		writeErr(w, http.StatusBadRequest, "指定名の拡張子は対象ファイルと同じにしてください")
		return
	}
	existing, existed, err := s.store.GetNamedFile(service, name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	srcKey := service + "/" + target.Identifier + target.Ext
	dstKey := service + "/" + name
	if err := s.b2.CopyMutable(r.Context(), srcKey, dstKey, contentType); err != nil {
		log.Printf("b2 copy %s -> %s: %v", srcKey, dstKey, err)
		writeErr(w, http.StatusBadGateway, "ストレージへの保存に失敗しました")
		return
	}
	now := time.Now().UTC()
	meta := &RootFileMeta{
		Name: name, Original: target.Original, Size: target.Size,
		ContentType: contentType, URL: s.cdnBase + "/" + dstKey,
		CreatedAt: now, UpdatedAt: now,
		BoundIdentifier: target.Identifier, BoundOriginal: target.Original,
	}
	if existed {
		meta.CreatedAt = existing.CreatedAt
	}
	if err := s.store.UpsertNamedFile(service, meta); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存に失敗しました")
		return
	}
	s.autoPurge(r.Context(), meta.URL)
	code := http.StatusCreated
	if existed {
		code = http.StatusOK
	}
	writeJSON(w, code, meta)
}

// purgeURLs asks Cloudflare to purge the given URLs from cache.
// Returns errPurgeNotConfigured when CF_API_TOKEN/CF_ZONE_ID are unset.
var errPurgeNotConfigured = fmt.Errorf("purge not configured")

func (s *Server) purgeURLs(ctx context.Context, urls []string) error {
	if s.cfToken == "" || s.cfZoneID == "" {
		return errPurgeNotConfigured
	}
	body, _ := json.Marshal(map[string]any{"files": urls})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.cfAPI+"/zones/"+s.cfZoneID+"/purge_cache", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("cloudflare purge: status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// autoPurge best-effort purges one CDN URL after a mutable file changes.
// Failures (including unconfigured token) are logged, never fatal.
func (s *Server) autoPurge(ctx context.Context, url string) {
	if err := s.purgeURLs(ctx, []string{url}); err != nil {
		if err != errPurgeNotConfigured {
			log.Printf("auto purge %s: %v", url, err)
		}
	}
}

// deleteWithPurge attempts to purge a just-deleted file's URL. When the
// purge cannot be confirmed, the entry is recorded as purge-pending so
// it stays visible until a retry succeeds or it is force-deleted.
// Returns true when a pending entry was recorded.
func (s *Server) deleteWithPurge(ctx context.Context, kind, service, name, path string) bool {
	url := s.cdnBase + "/" + path
	err := s.purgeURLs(ctx, []string{url})
	if err == nil {
		_ = s.store.DeletePurgePending(url)
		return false
	}
	lastErr := "Cloudflare APIトークンが未設定です"
	if err != errPurgeNotConfigured {
		lastErr = err.Error()
		log.Printf("purge after delete %s: %v", url, err)
	}
	if aerr := s.store.AddPurgePending(&PurgePending{
		URL: url, Path: path, Kind: kind, Service: service, Name: name,
		DeletedAt: time.Now().UTC(), LastError: lastErr,
	}); aerr != nil {
		log.Printf("record purge pending %s: %v", url, aerr)
	}
	return true
}

func (s *Server) handleListPurgePending(w http.ResponseWriter, r *http.Request, gated bool) {
	if !s.authorizeAdmin(w, r, gated) {
		return
	}
	items, err := s.store.ListPurgePending()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "purgeConfigured": s.cfToken != "" && s.cfZoneID != ""})
}

func (s *Server) handleRetryPurgePending(w http.ResponseWriter, r *http.Request, gated bool) {
	if !s.authorizeAdmin(w, r, gated) {
		return
	}
	var body struct {
		URLs []string `json:"urls"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
	items, err := s.store.ListPurgePending()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	want := map[string]bool{}
	for _, u := range body.URLs {
		want[u] = true
	}
	var targets []string
	for _, it := range items {
		if len(want) == 0 || want[it.URL] {
			targets = append(targets, it.URL)
		}
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"purged": []string{}, "remaining": items})
		return
	}
	if err := s.purgeURLs(r.Context(), targets); err != nil {
		if err == errPurgeNotConfigured {
			writeErr(w, http.StatusServiceUnavailable, "Cloudflare APIトークンが未設定のためパージを確認できません。リストに残ります")
			return
		}
		log.Printf("retry purge pending: %v", err)
		writeErr(w, http.StatusBadGateway, "Cloudflareへのパージに失敗しました。リストに残ります")
		return
	}
	for _, u := range targets {
		_ = s.store.DeletePurgePending(u)
	}
	remaining, _ := s.store.ListPurgePending()
	writeJSON(w, http.StatusOK, map[string]any{"purged": targets, "remaining": remaining})
}

func (s *Server) handleForceDeletePurgePending(w http.ResponseWriter, r *http.Request, gated bool) {
	if !s.authorizeAdmin(w, r, gated) {
		return
	}
	var body struct {
		URLs []string `json:"urls"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || len(body.URLs) == 0 {
		writeErr(w, http.StatusBadRequest, "urls を指定してください")
		return
	}
	for _, u := range body.URLs {
		if err := s.store.DeletePurgePending(u); err != nil {
			writeErr(w, http.StatusInternalServerError, "削除に失敗しました")
			return
		}
	}
	remaining, _ := s.store.ListPurgePending()
	writeJSON(w, http.StatusOK, map[string]any{"deleted": body.URLs, "remaining": remaining})
}

func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request, gated bool) {
	if !s.authorizeAdmin(w, r, gated) {
		return
	}
	var body struct {
		URLs []string `json:"urls"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || len(body.URLs) == 0 {
		writeErr(w, http.StatusBadRequest, "urls を指定してください")
		return
	}
	for _, u := range body.URLs {
		if !strings.HasPrefix(u, s.cdnBase+"/") {
			writeErr(w, http.StatusBadRequest, "cdn.tsunasora.com のURLだけパージできます")
			return
		}
	}
	if err := s.purgeURLs(r.Context(), body.URLs); err != nil {
		if err == errPurgeNotConfigured {
			writeErr(w, http.StatusServiceUnavailable, "Cloudflare APIトークンが未設定のためパージできません（CF_API_TOKEN / CF_ZONE_ID）")
			return
		}
		log.Printf("purge: %v", err)
		writeErr(w, http.StatusBadGateway, "Cloudflareへのパージに失敗しました")
		return
	}
	for _, u := range body.URLs {
		_ = s.store.DeletePurgePending(u)
	}
	writeJSON(w, http.StatusOK, map[string]any{"purged": body.URLs})
}

// Reserved bucket keys belong to the cdn.tsunasora.com service page itself.
func isReservedKey(name string) bool {
	switch name {
	case "index.html", "404.html", "index.txt", "logo.png", "favicon.ico":
		return true
	}
	return strings.HasPrefix(name, "_next/")
}

func (s *Server) handleBucketFiles(w http.ResponseWriter, r *http.Request, gated bool) {
	kind, _ := s.auth(r, gated)
	if kind == "" {
		writeErr(w, http.StatusUnauthorized, "認証が必要です")
		return
	}
	if kind != "admin" {
		writeErr(w, http.StatusForbidden, "バケット全体の一覧は管理者のみ確認できます")
		return
	}
	objects, err := s.b2.List(r.Context())
	if err != nil {
		log.Printf("b2 list: %v", err)
		writeErr(w, http.StatusBadGateway, "バケット一覧の取得に失敗しました")
		return
	}
	registered, err := s.store.RegisteredFiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	rootFiles, err := s.store.ListRootFiles()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "取得に失敗しました")
		return
	}
	rootByName := map[string]*RootFileMeta{}
	for _, rf := range rootFiles {
		rootByName[rf.Name] = rf
	}

	type bucketOut struct {
		Name         string    `json:"name"`
		Size         int64     `json:"size"`
		LastModified time.Time `json:"lastModified"`
		URL          string    `json:"url"`
		Status       string    `json:"status"` // registered | root | reserved | unregistered
		Service      string    `json:"service,omitempty"`
		Original     string    `json:"originalName,omitempty"`
	}
	out := make([]bucketOut, 0, len(objects))
	var total int64
	for _, o := range objects {
		item := bucketOut{
			Name: o.Name, Size: o.Size, LastModified: o.LastModified,
			URL: s.cdnBase + "/" + o.Name, Status: "unregistered",
		}
		if rf, ok := rootByName[o.Name]; ok {
			item.Status = "root"
			item.Original = rf.Original
		} else if r, ok := registered[o.Name]; ok {
			item.Status = "registered"
			item.Service = r.Service
			item.Original = r.Original
		} else if isReservedKey(o.Name) {
			item.Status = "reserved"
		}
		total += o.Size
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{
		"files": out, "count": len(out), "totalSize": total,
	})
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	// gated=true: only reachable via forward-auth ingress.
	// gated=false (/api/key/...): Bearer API key only, no gate.
	for _, p := range []struct {
		prefix string
		gated  bool
	}{{"/api", true}, {"/api/key", false}} {
		prefix, gated := p.prefix, p.gated
		mux.HandleFunc("POST "+prefix+"/services", func(w http.ResponseWriter, r *http.Request) {
			s.handleCreateService(w, r, gated)
		})
		mux.HandleFunc("GET "+prefix+"/services", func(w http.ResponseWriter, r *http.Request) {
			s.handleListServices(w, r, gated)
		})
		mux.HandleFunc("POST "+prefix+"/purge", func(w http.ResponseWriter, r *http.Request) {
			s.handlePurge(w, r, gated)
		})
		mux.HandleFunc("GET "+prefix+"/purge-pending", func(w http.ResponseWriter, r *http.Request) {
			s.handleListPurgePending(w, r, gated)
		})
		mux.HandleFunc("POST "+prefix+"/purge-pending/retry", func(w http.ResponseWriter, r *http.Request) {
			s.handleRetryPurgePending(w, r, gated)
		})
		mux.HandleFunc("POST "+prefix+"/purge-pending/force-delete", func(w http.ResponseWriter, r *http.Request) {
			s.handleForceDeletePurgePending(w, r, gated)
		})
		mux.HandleFunc("GET "+prefix+"/bucket/files", func(w http.ResponseWriter, r *http.Request) {
			s.handleBucketFiles(w, r, gated)
		})
		mux.HandleFunc("POST "+prefix+"/root/files", func(w http.ResponseWriter, r *http.Request) {
			s.handleUploadRootFile(w, r, gated)
		})
		mux.HandleFunc("GET "+prefix+"/root/files", func(w http.ResponseWriter, r *http.Request) {
			s.handleListRootFiles(w, r, gated)
		})
		mux.HandleFunc("DELETE "+prefix+"/root/files/{name}", func(w http.ResponseWriter, r *http.Request) {
			s.handleDeleteRootFile(w, r, gated, r.PathValue("name"))
		})
		mux.HandleFunc("POST "+prefix+"/services/{service}/key", func(w http.ResponseWriter, r *http.Request) {
			s.handleReissueKey(w, r, gated, r.PathValue("service"))
		})
		mux.HandleFunc("POST "+prefix+"/services/{service}/files", func(w http.ResponseWriter, r *http.Request) {
			s.handleUpload(w, r, gated, r.PathValue("service"))
		})
		mux.HandleFunc("GET "+prefix+"/services/{service}/files", func(w http.ResponseWriter, r *http.Request) {
			s.handleListFiles(w, r, gated, r.PathValue("service"))
		})
		mux.HandleFunc("DELETE "+prefix+"/services/{service}/files/{identifier}", func(w http.ResponseWriter, r *http.Request) {
			s.handleDeleteFile(w, r, gated, r.PathValue("service"), r.PathValue("identifier"))
		})
		mux.HandleFunc("POST "+prefix+"/services/{service}/named-files", func(w http.ResponseWriter, r *http.Request) {
			s.handleUploadNamedFile(w, r, gated, r.PathValue("service"))
		})
		mux.HandleFunc("GET "+prefix+"/services/{service}/named-files", func(w http.ResponseWriter, r *http.Request) {
			s.handleListNamedFiles(w, r, gated, r.PathValue("service"))
		})
		mux.HandleFunc("POST "+prefix+"/services/{service}/named-files/bind", func(w http.ResponseWriter, r *http.Request) {
			s.handleBindNamedFile(w, r, gated, r.PathValue("service"))
		})
		mux.HandleFunc("DELETE "+prefix+"/services/{service}/named-files/{name}", func(w http.ResponseWriter, r *http.Request) {
			s.handleDeleteNamedFile(w, r, gated, r.PathValue("service"), r.PathValue("name"))
		})
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	_ = mime.TypeByExtension // keep mime import if unused elsewhere
	dataDir := envOr("DATA_DIR", "/data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatal(err)
	}
	store, dialect, err := openStore(os.Getenv("DATABASE_URL"), dataDir)
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()
	log.Printf("metadata store: %s", dialect)
	b2, err := NewB2(
		os.Getenv("B2_KEY_ID"), os.Getenv("B2_APPLICATION_KEY"),
		envOr("B2_BUCKET", ""),
		envOr("B2_ENDPOINT", ""),
		envOr("B2_REGION", ""),
	)
	if err != nil {
		log.Fatal(err)
	}
	srv := &Server{
		store: store, b2: b2,
		adminKey: os.Getenv("ADMIN_API_KEY"),
		cfToken:  os.Getenv("CF_API_TOKEN"),
		cfZoneID: os.Getenv("CF_ZONE_ID"),
		cfAPI:    envOr("CF_API_BASE", "https://api.cloudflare.com/client/v4"),
		cdnBase:  strings.TrimRight(envOr("CDN_BASE_URL", "https://cdn.tsunasora.com"), "/"),
	}
	addr := ":" + envOr("PORT", "8080")
	log.Printf("tsunasora cdn api listening on %s", addr)
	log.Fatal(http.ListenAndServe(addr, srv.routes()))
}
