package store

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	sitter "github.com/smacker/go-tree-sitter"
	csslang "github.com/smacker/go-tree-sitter/css"
	golang "github.com/smacker/go-tree-sitter/golang"
	"github.com/smacker/go-tree-sitter/java"
	"github.com/smacker/go-tree-sitter/javascript"
	rustlang "github.com/smacker/go-tree-sitter/rust"
	tsxlang "github.com/smacker/go-tree-sitter/typescript/tsx"
	tslang "github.com/smacker/go-tree-sitter/typescript/typescript"

	_ "modernc.org/sqlite"
)

const dbFileName = ".codesitter/index.db"
const lockFileName = ".codesitter/index.lock"
const CurrentIndexVersion = "4"

var statusExcludedDirs = map[string]struct{}{
	".angular": {}, ".cache": {}, ".codesitter": {}, ".git": {}, ".hg": {}, ".next": {},
	".nuxt": {}, ".parcel-cache": {}, ".pnpm": {}, ".svelte-kit": {}, ".svn": {}, ".turbo": {},
	".vite": {}, ".yarn": {}, "bower_components": {}, "build": {}, "coverage": {}, "dist": {},
	"jspm_packages": {}, "node_modules": {}, "out": {}, "target": {}, "vendor": {},
}

var ErrNotIndexed = errors.New("project not indexed")
var ErrLocked = errors.New("index already running")

type Lock struct {
	path  string
	token string
}

type lockOwner struct {
	PID         int    `json:"pid"`
	Host        string `json:"host"`
	ProcessBorn string `json:"process_born"`
	Token       string `json:"token"`
	CreatedAt   string `json:"created_at"`
}

type FileRecord struct {
	RelPath     string
	Language    string
	ContentHash string
	MtimeNS     int64
	SizeBytes   int64
	Snapshot    []byte
}

type SymbolRecord struct {
	RelPath   string
	Name      string
	Kind      string
	StartLine int
	EndLine   int
	Signature string
	Language  string
	Evidence  string
}

// QueryOptions narrows a query before its result limit is applied.
type QueryOptions struct {
	AllowFile func(relPath string) bool
}

type CallRecord struct {
	RelPath         string
	CallerName      string
	CallerStartLine int
	CalleeName      string
	CallSiteLine    int
	CallSiteColumn  int
	Snippet         string
}

type CallSiteRecord struct {
	RelPath         string
	Language        string
	CallerName      string
	CallerKind      string
	CallerStartLine int
	CallerEndLine   int
	CalleeName      string
	CallSiteLine    int
	CallSiteColumn  int
	Resolution      string
	Snippet         string
}

var importRE = regexp.MustCompile(`^\s*import\s+.*?from\s+['\"]([^'\"]+)['\"]|^\s*import\s+['\"]([^'\"]+)['\"]`)
var rustUseRE = regexp.MustCompile(`^\s*(pub(\([^)]*\))?\s+)?use\s+([^;]+);`)

var rustUseStartRE = regexp.MustCompile(`^\s*(pub(\([^)]*\))?\s+)?use\b`)

type rustUseStatement struct {
	Module    string
	Signature string
	StartLine int
}

type IndexStats struct {
	FilesScanned     int
	FilesIndexed     int
	SymbolsWritten   int
	RelationsWritten int
}

type Summary struct {
	Version                string
	CreatedAt              time.Time
	UpdatedAt              time.Time
	LastFullReconciliation time.Time
	LastTargetedUpdate     time.Time
	LanguageSet            []string
	LanguageScope          []string
	FileCount              int
	SymbolCount            int
	RelationCount          int
	StaleFiles             int
	DeletedFiles           int
	NewFiles               int
	MissingLanguages       []string
}

func DBPath(projectPath string) string {
	return filepath.Join(projectPath, dbFileName)
}

func LockPath(projectPath string) string {
	return filepath.Join(projectPath, lockFileName)
}

func AcquireLock(projectPath string) (*Lock, error) {
	lockPath := LockPath(projectPath)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	if lock, err := createOwnedLock(lockPath); err == nil {
		return lock, nil
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if lock, recovered, err := recoverStaleLock(lockPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, ErrLocked
		}
		return nil, err
	} else if recovered {
		return lock, nil
	}
	return nil, ErrLocked
}

func (l *Lock) Release() error {
	if l == nil || l.path == "" {
		return nil
	}
	contents, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var owner lockOwner
	if json.Unmarshal(contents, &owner) != nil || owner.Token != l.token {
		return fmt.Errorf("index lock ownership changed before release")
	}
	if err := os.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func createOwnedLock(lockPath string) (*Lock, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	birth, err := processBirth(os.Getpid())
	if err != nil {
		return nil, err
	}
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, err
	}
	owner := lockOwner{PID: os.Getpid(), Host: host, ProcessBorn: birth, Token: hex.EncodeToString(tokenBytes), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	data, err := json.Marshal(owner)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(filepath.Dir(lockPath), ".index-lock-*")
	if err != nil {
		return nil, err
	}
	tempPath := f.Name()
	defer os.Remove(tempPath)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	// Publish only a complete owner record; linking fails atomically if another
	// process already owns the lock path.
	if err := os.Link(tempPath, lockPath); err != nil {
		return nil, err
	}
	return &Lock{path: lockPath, token: owner.Token}, nil
}

func recoverStaleLock(lockPath string) (*Lock, bool, error) {
	gate, err := os.OpenFile(lockPath+".recovery", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, err
	}
	defer gate.Close()
	if err := syscall.Flock(int(gate.Fd()), syscall.LOCK_EX); err != nil {
		return nil, false, err
	}
	defer syscall.Flock(int(gate.Fd()), syscall.LOCK_UN)

	contents, err := os.ReadFile(lockPath)
	if errors.Is(err, os.ErrNotExist) {
		lock, createErr := createOwnedLock(lockPath)
		return lock, createErr == nil, createErr
	}
	if err != nil {
		return nil, false, err
	}
	var owner lockOwner
	if err := json.Unmarshal(contents, &owner); err != nil || owner.PID <= 0 || owner.Token == "" || owner.Host == "" {
		// Legacy timestamp-only locks have no owner identity; age cannot prove
		// that their owner is gone, so leave them untouched.
		return nil, false, nil
	}
	if owner.Host != hostnameOrEmpty() || processIsSame(owner.PID, owner.ProcessBorn) {
		return nil, false, nil
	}
	// Hold the recovery gate while replacing the stale lock so only one
	// recoverer can proceed. A normal acquirer can still win the atomic link
	// race; in that case createOwnedLock returns os.ErrExist and nobody steals it.
	if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	lock, err := createOwnedLock(lockPath)
	return lock, err == nil, err
}

func hostnameOrEmpty() string {
	host, _ := os.Hostname()
	return host
}

func processIsSame(pid int, expectedBirth string) bool {
	if pid <= 0 || expectedBirth == "" {
		return true // Unknown identity is treated conservatively as alive.
	}
	if runtime.GOOS == "linux" {
		birth, err := processBirth(pid)
		if errors.Is(err, os.ErrNotExist) {
			return false
		}
		if err != nil {
			return true
		}
		return birth == expectedBirth
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if err := process.Signal(syscall.Signal(0)); err != nil {
		if errors.Is(err, syscall.EPERM) {
			return true
		}
		if !errors.Is(err, os.ErrProcessDone) {
			return false
		}
		return false
	}
	return true
}

func processBirth(pid int) (string, error) {
	if runtime.GOOS != "linux" {
		return "pid-only", nil
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", err
	}
	// comm is parenthesized and may contain spaces; starttime is field 22.
	closeComm := strings.LastIndexByte(string(stat), ')')
	if closeComm < 0 {
		return "", fmt.Errorf("malformed process stat for pid %d", pid)
	}
	fields := strings.Fields(string(stat[closeComm+1:]))
	if len(fields) <= 19 {
		return "", fmt.Errorf("malformed process stat for pid %d", pid)
	}
	return fields[19], nil
}

func Open(projectPath string) (*sql.DB, error) {
	dbPath := DBPath(projectPath)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}

	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return db, nil
}

func RecordIndex(db *sql.DB, projectPath string, langs, languageScope []string, mode string, stats IndexStats) error {
	now := time.Now().UTC()
	langCSV := joinCSV(langs)
	scopeCSV := joinCSV(languageScope)

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	_, err = tx.Exec(`
INSERT INTO projects(root_path, index_version, created_at, updated_at, language_set, language_scope)
VALUES (?, '4', ?, ?, ?, ?)
ON CONFLICT(root_path)
DO UPDATE SET index_version=excluded.index_version, updated_at=excluded.updated_at, language_set=excluded.language_set, language_scope=excluded.language_scope
`, projectPath, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), langCSV, scopeCSV)
	if err != nil {
		return err
	}

	_, err = tx.Exec(`
INSERT INTO index_runs(root_path, mode, started_at, ended_at, files_scanned, files_indexed, status)
VALUES (?, ?, ?, ?, ?, ?, 'success')
`, projectPath, mode, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), stats.FilesScanned, stats.FilesIndexed)
	if err != nil {
		return err
	}

	return tx.Commit()
}

func HasIndex(db *sql.DB, projectPath string) (bool, error) {
	var c int
	err := db.QueryRow(`SELECT COUNT(1) FROM projects WHERE root_path = ?`, projectPath).Scan(&c)
	if err != nil {
		return false, err
	}
	return c > 0, nil
}

func GetSummary(db *sql.DB, projectPath string) (Summary, error) {
	s, err := GetIndexSummary(db, projectPath)
	if err != nil {
		return s, err
	}
	recs, err := GetIndexedFiles(db, projectPath)
	if err != nil {
		return s, err
	}
	indexed := make(map[string]struct{}, len(recs))
	for _, rec := range recs {
		indexed[rec.RelPath] = struct{}{}
		full := filepath.Join(projectPath, rec.RelPath)
		st, statErr := os.Stat(full)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				s.DeletedFiles++
			}
			continue
		}
		if st.ModTime().UnixNano() != rec.MtimeNS || st.Size() != rec.SizeBytes {
			s.StaleFiles++
		}
	}
	scan, err := scanSourceFiles(projectPath, indexed, s.LanguageScope)
	if err != nil {
		return s, err
	}
	s.NewFiles = scan.NewFiles
	indexedLanguages := make(map[string]struct{}, len(s.LanguageSet))
	for _, language := range s.LanguageSet {
		indexedLanguages[language] = struct{}{}
	}
	for language := range scan.DetectedLanguages {
		if _, ok := indexedLanguages[language]; !ok {
			s.MissingLanguages = append(s.MissingLanguages, language)
		}
	}
	sort.Strings(s.MissingLanguages)
	return s, nil
}

func GetIndexSummary(db *sql.DB, projectPath string) (Summary, error) {
	var s Summary
	var languageSet string
	var languageScope string
	var createdAt string
	var updatedAt string

	err := db.QueryRow(`
SELECT index_version, created_at, updated_at, language_set, language_scope
FROM projects
WHERE root_path = ?
`, projectPath).Scan(&s.Version, &createdAt, &updatedAt, &languageSet, &languageScope)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotIndexed
	}
	if err != nil {
		return s, err
	}

	s.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	s.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedAt)
	s.LanguageSet = splitCSV(languageSet)
	s.LanguageScope = splitCSV(languageScope)

	if err := db.QueryRow(`SELECT COUNT(1) FROM files WHERE root_path=?`, projectPath).Scan(&s.FileCount); err != nil {
		return s, err
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM symbols WHERE root_path=?`, projectPath).Scan(&s.SymbolCount); err != nil {
		return s, err
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM relations WHERE root_path=?`, projectPath).Scan(&s.RelationCount); err != nil {
		return s, err
	}
	var lastFull, lastTargeted sql.NullString
	if err := db.QueryRow(`SELECT MAX(CASE WHEN mode='full' THEN ended_at END), MAX(CASE WHEN mode='targeted' THEN ended_at END) FROM index_runs WHERE root_path=? AND status='success'`, projectPath).Scan(&lastFull, &lastTargeted); err != nil {
		return s, err
	}
	if lastFull.Valid {
		s.LastFullReconciliation, _ = time.Parse(time.RFC3339Nano, lastFull.String)
	}
	if lastTargeted.Valid {
		s.LastTargetedUpdate, _ = time.Parse(time.RFC3339Nano, lastTargeted.String)
	}

	return s, nil
}

type sourceScan struct {
	NewFiles          int
	DetectedLanguages map[string]int
}

func scanSourceFiles(root string, indexed map[string]struct{}, languages []string) (sourceScan, error) {
	selected := make(map[string]struct{}, len(languages))
	for _, language := range languages {
		selected[language] = struct{}{}
	}
	out := sourceScan{DetectedLanguages: map[string]int{}}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if _, skip := statusExcludedDirs[strings.ToLower(entry.Name())]; skip {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		language, ok := sourceLanguage(filepath.Ext(path))
		if !ok {
			return nil
		}
		out.DetectedLanguages[language]++
		if _, selectedLanguage := selected[language]; !selectedLanguage {
			return nil
		}
		relPath, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if _, exists := indexed[filepath.ToSlash(relPath)]; !exists {
			out.NewFiles++
		}
		return nil
	})
	return out, err
}

// DetectSourceLanguages returns supported on-disk source languages and their file counts.
func DetectSourceLanguages(root string) (map[string]int, error) {
	scan, err := scanSourceFiles(root, nil, nil)
	if err != nil {
		return nil, err
	}
	return scan.DetectedLanguages, nil
}

func sourceLanguage(ext string) (string, bool) {
	switch strings.ToLower(ext) {
	case ".js", ".mjs", ".cjs":
		return "javascript", true
	case ".ts":
		return "typescript", true
	case ".tsx":
		return "tsx", true
	case ".go":
		return "go", true
	case ".java":
		return "java", true
	case ".rs":
		return "rust", true
	case ".css":
		return "css", true
	case ".scss":
		return "scss", true
	case ".sass":
		return "sass", true
	default:
		return "", false
	}
}

func HashFile(path string) (string, int64, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, 0, err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", 0, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return "", 0, 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), st.ModTime().UnixNano(), st.Size(), nil
}

func GetIndexedFiles(db *sql.DB, projectPath string) ([]FileRecord, error) {
	rows, err := db.Query(`SELECT rel_path, language, content_hash, mtime_ns, size_bytes FROM files WHERE root_path=? ORDER BY rel_path`, projectPath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []FileRecord{}
	for rows.Next() {
		var r FileRecord
		if err := rows.Scan(&r.RelPath, &r.Language, &r.ContentHash, &r.MtimeNS, &r.SizeBytes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func GetIndexedSource(db *sql.DB, projectPath, relPath string) ([]byte, error) {
	var source []byte
	if err := db.QueryRow(`SELECT source_text FROM files WHERE root_path=? AND rel_path=?`, projectPath, relPath).Scan(&source); err != nil {
		return nil, fmt.Errorf("read indexed source snapshot %q: %w", relPath, err)
	}
	if source == nil {
		return nil, fmt.Errorf("indexed source snapshot %q is missing; run a full reconciliation", relPath)
	}
	return source, nil
}

func SyncFiles(db *sql.DB, projectPath string, files []FileRecord) (int, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	current := map[string]FileRecord{}
	existing, err := GetIndexedFiles(db, projectPath)
	if err != nil {
		return 0, err
	}
	for _, e := range existing {
		current[e.RelPath] = e
	}

	indexed := 0
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seen := map[string]struct{}{}
	for _, f := range files {
		seen[f.RelPath] = struct{}{}
		prev, ok := current[f.RelPath]
		if !ok || prev.ContentHash != f.ContentHash {
			indexed++
		}
		_, err = tx.Exec(`
INSERT INTO files(root_path, rel_path, language, content_hash, mtime_ns, size_bytes, indexed_at, source_text)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(root_path, rel_path)
DO UPDATE SET language=excluded.language, content_hash=excluded.content_hash, mtime_ns=excluded.mtime_ns, size_bytes=excluded.size_bytes, indexed_at=excluded.indexed_at,
source_text=CASE WHEN excluded.source_text IS NULL THEN files.source_text ELSE excluded.source_text END
`, projectPath, f.RelPath, f.Language, f.ContentHash, f.MtimeNS, f.SizeBytes, now, nullableSnapshot(f.Snapshot))
		if err != nil {
			return 0, err
		}
	}

	for _, e := range existing {
		if _, ok := seen[e.RelPath]; !ok {
			if err = deleteFileTx(tx, projectPath, e.RelPath); err != nil {
				return 0, err
			}
		}
	}

	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return indexed, nil
}

func UpdateFiles(db *sql.DB, projectPath string, files []FileRecord, deletedPaths []string) (int, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	current := map[string]FileRecord{}
	existing, err := GetIndexedFiles(db, projectPath)
	if err != nil {
		return 0, err
	}
	for _, item := range existing {
		current[item.RelPath] = item
	}
	indexed := 0
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, file := range files {
		prev, ok := current[file.RelPath]
		if !ok || prev.ContentHash != file.ContentHash || prev.Language != file.Language {
			indexed++
		}
		if _, err = tx.Exec(`
INSERT INTO files(root_path, rel_path, language, content_hash, mtime_ns, size_bytes, indexed_at, source_text)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(root_path, rel_path)
DO UPDATE SET language=excluded.language, content_hash=excluded.content_hash, mtime_ns=excluded.mtime_ns, size_bytes=excluded.size_bytes, indexed_at=excluded.indexed_at,
source_text=CASE WHEN excluded.source_text IS NULL THEN files.source_text ELSE excluded.source_text END
`, projectPath, file.RelPath, file.Language, file.ContentHash, file.MtimeNS, file.SizeBytes, now, nullableSnapshot(file.Snapshot)); err != nil {
			return 0, err
		}
	}
	for _, relPath := range deletedPaths {
		if err = deleteFileTx(tx, projectPath, relPath); err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return indexed, nil
}

func nullableSnapshot(snapshot []byte) any {
	if snapshot == nil {
		return nil
	}
	if len(snapshot) == 0 {
		return ""
	}
	return snapshot
}

func deleteFileTx(tx *sql.Tx, projectPath, relPath string) error {
	if _, err := tx.Exec(`DELETE FROM symbols WHERE root_path=? AND file_id IN (SELECT id FROM files WHERE root_path=? AND rel_path=?)`, projectPath, projectPath, relPath); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM files WHERE root_path=? AND rel_path=?`, projectPath, relPath)
	return err
}

func ReplaceSymbolsForFile(db *sql.DB, projectPath, relPath string, symbols []SymbolRecord) error {
	return ReplaceSymbolsForFiles(db, projectPath, map[string][]SymbolRecord{relPath: symbols})
}

func ReplaceSymbolsForFiles(db *sql.DB, projectPath string, symbolsByFile map[string][]SymbolRecord) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	fileIDStmt, err := tx.Prepare(`SELECT id FROM files WHERE root_path=? AND rel_path=?`)
	if err != nil {
		return err
	}
	defer fileIDStmt.Close()
	deleteStmt, err := tx.Prepare(`DELETE FROM symbols WHERE root_path=? AND file_id=?`)
	if err != nil {
		return err
	}
	defer deleteStmt.Close()
	insertStmt, err := tx.Prepare(`
INSERT INTO symbols(root_path, file_id, name, kind, signature, start_line, end_line, visibility, doc)
VALUES (?, ?, ?, ?, ?, ?, ?, '', '')
	`)
	if err != nil {
		return err
	}
	defer insertStmt.Close()

	for relPath, symbols := range symbolsByFile {
		var fileID int64
		if err = fileIDStmt.QueryRow(projectPath, relPath).Scan(&fileID); err != nil {
			return err
		}
		if _, err = deleteStmt.Exec(projectPath, fileID); err != nil {
			return err
		}
		for _, symbol := range symbols {
			if _, err = insertStmt.Exec(projectPath, fileID, symbol.Name, symbol.Kind, symbol.Signature, symbol.StartLine, symbol.EndLine); err != nil {
				return err
			}
		}
	}

	if err = tx.Commit(); err != nil {
		return err
	}
	return nil
}

func FindDeclarations(db *sql.DB, projectPath, name string, limit int, opts QueryOptions) ([]SymbolRecord, error) {
	if limit <= 0 {
		return []SymbolRecord{}, nil
	}
	rows, err := db.Query(`
SELECT f.rel_path, s.name, s.kind, s.start_line, s.end_line, s.signature, f.language
FROM symbols s
JOIN files f ON f.id = s.file_id
WHERE s.root_path=? AND s.name LIKE ? ESCAPE '\'
ORDER BY CASE WHEN s.name=? THEN 0 WHEN s.name LIKE ? ESCAPE '\' THEN 1 ELSE 2 END, f.rel_path, s.start_line
`, projectPath, "%"+escapeLike(name)+"%", name, escapeLike(name)+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []SymbolRecord{}
	for rows.Next() {
		var r SymbolRecord
		if err := rows.Scan(&r.RelPath, &r.Name, &r.Kind, &r.StartLine, &r.EndLine, &r.Signature, &r.Language); err != nil {
			return nil, err
		}
		if opts.AllowFile != nil && !opts.AllowFile(r.RelPath) {
			continue
		}
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func FileOutline(db *sql.DB, projectPath, relPath string, limit int, opts QueryOptions) ([]SymbolRecord, error) {
	if limit <= 0 {
		return []SymbolRecord{}, nil
	}
	rows, err := db.Query(`
SELECT f.rel_path, s.name, s.kind, s.start_line, s.end_line, s.signature, f.language
FROM symbols s
JOIN files f ON f.id = s.file_id
WHERE s.root_path=? AND f.rel_path=?
ORDER BY s.start_line
`, projectPath, relPath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SymbolRecord{}
	for rows.Next() {
		var r SymbolRecord
		if err := rows.Scan(&r.RelPath, &r.Name, &r.Kind, &r.StartLine, &r.EndLine, &r.Signature, &r.Language); err != nil {
			return nil, err
		}
		if opts.AllowFile != nil && !opts.AllowFile(r.RelPath) {
			continue
		}
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func LanguageSetFromFiles(files []FileRecord) []string {
	m := map[string]struct{}{}
	for _, f := range files {
		m[f.Language] = struct{}{}
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func RecomputeRelations(db *sql.DB, projectPath string, calls []CallRecord, changedPaths []string) error {
	changed := make(map[string]struct{}, len(changedPaths))
	for _, path := range changedPaths {
		changed[path] = struct{}{}
	}
	existingCalls, err := getCallRecords(db, projectPath)
	if err != nil {
		return err
	}
	for _, call := range existingCalls {
		if _, wasChanged := changed[call.RelPath]; !wasChanged {
			calls = append(calls, call)
		}
	}
	targetByName := map[string][]int64{}
	callerIDs := map[callerSymbolKey]int64{}
	rows, err := db.Query(`SELECT id, name FROM symbols WHERE root_path=?`, projectPath)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return err
		}
		targetByName[name] = append(targetByName[name], id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = db.Query(`
SELECT s.id, f.rel_path, s.name, s.start_line
FROM symbols s JOIN files f ON f.id=s.file_id
WHERE s.root_path=?`, projectPath)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		var key callerSymbolKey
		if err := rows.Scan(&id, &key.relPath, &key.name, &key.startLine); err != nil {
			rows.Close()
			return err
		}
		callerIDs[key] = id
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	files, err := GetIndexedFiles(db, projectPath)
	if err != nil {
		return err
	}

	importModules := make([]string, 0)
	for _, f := range files {
		source, err := GetIndexedSource(db, projectPath, f.RelPath)
		if err != nil {
			return err
		}
		sourceText := string(source)
		s := bufio.NewScanner(strings.NewReader(sourceText))
		for s.Scan() {
			line := s.Text()
			for _, mod := range importedModules(line) {
				importModules = append(importModules, "imports:"+mod)
			}
		}
		if f.Language == "rust" {
			for _, use := range rustUseStatements(sourceText) {
				importModules = append(importModules, "imports:"+use.Module)
			}
		}
		_ = s.Err()
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM relations WHERE root_path=?`, projectPath); err != nil {
		return err
	}
	importStmt, err := tx.Prepare(`INSERT INTO relations(root_path, from_symbol_id, to_symbol_id, type) VALUES (?, NULL, NULL, ?)`)
	if err != nil {
		return err
	}
	defer importStmt.Close()
	for _, module := range importModules {
		if _, err := importStmt.Exec(projectPath, module); err != nil {
			return err
		}
	}
	callStmt, err := tx.Prepare(`INSERT INTO relations(root_path, from_symbol_id, to_symbol_id, type, call_site_line, call_site_column, target_name, snippet, resolution) VALUES (?, ?, ?, 'calls', ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer callStmt.Close()
	seenCalls := make(map[[3]int64]struct{}, len(calls))
	for _, call := range calls {
		fromID, ok := callerIDs[callerSymbolKey{relPath: call.RelPath, name: call.CallerName, startLine: call.CallerStartLine}]
		if !ok {
			continue
		}
		matches := targetByName[call.CalleeName]
		var targetID any
		resolution := "unresolved"
		if len(matches) == 1 {
			targetID = matches[0]
			resolution = "heuristic_name_match"
		} else if len(matches) > 1 {
			resolution = "ambiguous_name_match"
		}
		edge := [3]int64{fromID, int64(call.CallSiteLine), int64(call.CallSiteColumn)}
		if _, exists := seenCalls[edge]; exists {
			continue
		}
		seenCalls[edge] = struct{}{}
		if _, err := callStmt.Exec(projectPath, fromID, targetID, call.CallSiteLine, call.CallSiteColumn, call.CalleeName, call.Snippet, resolution); err != nil {
			return err
		}
	}

	return tx.Commit()
}

type callerSymbolKey struct {
	relPath   string
	name      string
	startLine int
}

func getCallRecords(db *sql.DB, projectPath string) ([]CallRecord, error) {
	rows, err := db.Query(`
SELECT f.rel_path, s.name, s.start_line, r.target_name, r.call_site_line, r.call_site_column, r.snippet
FROM relations r
JOIN symbols s ON s.id=r.from_symbol_id
JOIN files f ON f.id=s.file_id
WHERE r.root_path=? AND r.type='calls' AND r.target_name<>''
ORDER BY f.rel_path, r.call_site_line, r.call_site_column`, projectPath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []CallRecord
	for rows.Next() {
		var call CallRecord
		if err := rows.Scan(&call.RelPath, &call.CallerName, &call.CallerStartLine, &call.CalleeName, &call.CallSiteLine, &call.CallSiteColumn, &call.Snippet); err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	return calls, rows.Err()
}

func FindCallers(db *sql.DB, projectPath, symbol string, limit int, opts QueryOptions) ([]CallSiteRecord, error) {
	if limit <= 0 {
		return []CallSiteRecord{}, nil
	}
	rows, err := db.Query(`
SELECT sf.rel_path, sf.language, ss.name, ss.kind, ss.start_line, ss.end_line, r.target_name, r.call_site_line, r.call_site_column, r.resolution, r.snippet
FROM relations r
JOIN symbols ss ON ss.id = r.from_symbol_id
JOIN files sf ON sf.id = ss.file_id
WHERE r.root_path=? AND r.type='calls' AND r.target_name=?
ORDER BY sf.rel_path, r.call_site_line, r.call_site_column, ss.start_line
`, projectPath, symbol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := []CallSiteRecord{}
	for rows.Next() {
		var r CallSiteRecord
		if err := rows.Scan(&r.RelPath, &r.Language, &r.CallerName, &r.CallerKind, &r.CallerStartLine, &r.CallerEndLine, &r.CalleeName, &r.CallSiteLine, &r.CallSiteColumn, &r.Resolution, &r.Snippet); err != nil {
			return nil, err
		}
		if opts.AllowFile != nil && !opts.AllowFile(r.RelPath) {
			continue
		}
		res = append(res, r)
		if len(res) >= limit {
			break
		}
	}
	return res, rows.Err()
}

func FindCallees(db *sql.DB, projectPath, symbol string, limit int, opts QueryOptions) ([]CallSiteRecord, error) {
	if limit <= 0 {
		return []CallSiteRecord{}, nil
	}
	rows, err := db.Query(`
SELECT tf.rel_path, tf.language, ss.name, ss.kind, ss.start_line, ss.end_line, r.target_name, r.call_site_line, r.call_site_column, r.resolution, r.snippet
FROM relations r
JOIN symbols ss ON ss.id = r.from_symbol_id
JOIN files tf ON tf.id = ss.file_id
WHERE r.root_path=? AND r.type='calls' AND ss.name=?
ORDER BY tf.rel_path, r.call_site_line, r.call_site_column, ss.start_line
`, projectPath, symbol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := []CallSiteRecord{}
	for rows.Next() {
		var r CallSiteRecord
		if err := rows.Scan(&r.RelPath, &r.Language, &r.CallerName, &r.CallerKind, &r.CallerStartLine, &r.CallerEndLine, &r.CalleeName, &r.CallSiteLine, &r.CallSiteColumn, &r.Resolution, &r.Snippet); err != nil {
			return nil, err
		}
		if opts.AllowFile != nil && !opts.AllowFile(r.RelPath) {
			continue
		}
		res = append(res, r)
		if len(res) >= limit {
			break
		}
	}
	return res, rows.Err()
}

func FindImporters(db *sql.DB, projectPath, module string, limit int, opts QueryOptions) ([]SymbolRecord, error) {
	if module == "" || limit <= 0 {
		return []SymbolRecord{}, nil
	}
	files, err := GetIndexedFiles(db, projectPath)
	if err != nil {
		return nil, err
	}
	out := []SymbolRecord{}
	for _, f := range files {
		if opts.AllowFile != nil && !opts.AllowFile(f.RelPath) {
			continue
		}
		b, err := GetIndexedSource(db, projectPath, f.RelPath)
		if err != nil {
			return nil, err
		}
		fileResults, err := findSyntaxImporters(f.RelPath, f.Language, b, module)
		if err != nil {
			return nil, err
		}
		sort.SliceStable(fileResults, func(i, j int) bool {
			return fileResults[i].StartLine < fileResults[j].StartLine
		})
		for _, result := range fileResults {
			out = append(out, result)
			if len(out) >= limit {
				return out, nil
			}
		}
	}
	return out, nil
}

func findSyntaxImporters(relPath, lang string, source []byte, module string) ([]SymbolRecord, error) {
	language, ok := importerLanguage(lang)
	if !ok {
		return nil, nil
	}
	parser := sitter.NewParser()
	defer parser.Close()
	parser.SetLanguage(language)
	tree, err := parser.ParseCtx(context.Background(), nil, source)
	if err != nil {
		return nil, err
	}
	defer tree.Close()

	matches := []SymbolRecord{}
	var walk func(*sitter.Node)
	walk = func(node *sitter.Node) {
		if node == nil {
			return
		}
		if isImporterNode(lang, node.Type()) {
			text := string(source[node.StartByte():node.EndByte()])
			path := importerPath(node, source, lang)
			if importPathMatches(path, module) {
				line := int(node.StartPoint().Row) + 1
				matches = append(matches, SymbolRecord{
					RelPath: relPath, Name: module, Kind: "import", StartLine: line, EndLine: line,
					Signature: boundedText(text), Language: lang,
					Evidence: "syntax-aware import path match; module resolution is not verified",
				})
			}
			// Import nodes can contain nested nodes with the same type; the outer
			// declaration is the one result users need.
			return
		}
		for i := 0; i < int(node.NamedChildCount()); i++ {
			walk(node.NamedChild(i))
		}
	}
	walk(tree.RootNode())
	return matches, nil
}

func isImporterNode(lang, nodeType string) bool {
	switch lang {
	case "go":
		return nodeType == "import_spec"
	case "java":
		return nodeType == "import_declaration"
	case "javascript", "typescript", "tsx":
		return nodeType == "import_statement" || nodeType == "export_statement"
	case "rust":
		return nodeType == "use_declaration"
	case "css", "scss", "sass":
		return nodeType == "import_statement"
	default:
		return false
	}
}

func importerLanguage(lang string) (*sitter.Language, bool) {
	switch lang {
	case "go":
		return golang.GetLanguage(), true
	case "java":
		return java.GetLanguage(), true
	case "javascript":
		return javascript.GetLanguage(), true
	case "typescript":
		return tslang.GetLanguage(), true
	case "tsx":
		return tsxlang.GetLanguage(), true
	case "rust":
		return rustlang.GetLanguage(), true
	case "css", "scss", "sass":
		return csslang.GetLanguage(), true
	default:
		return nil, false
	}
}

func importerPath(node *sitter.Node, source []byte, lang string) string {
	if lang == "rust" || lang == "java" {
		return string(source[node.StartByte():node.EndByte()])
	}
	var path string
	var walk func(*sitter.Node)
	walk = func(current *sitter.Node) {
		if current == nil || path != "" {
			return
		}
		if current.Type() == "string" || current.Type() == "interpreted_string_literal" || current.Type() == "raw_string_literal" || current.Type() == "string_value" {
			raw := string(source[current.StartByte():current.EndByte()])
			if unquoted, err := strconv.Unquote(raw); err == nil {
				path = unquoted
			} else {
				path = strings.Trim(raw, "'\"` ")
			}
			return
		}
		for i := 0; i < int(current.NamedChildCount()); i++ {
			walk(current.NamedChild(i))
		}
	}
	walk(node)
	return path
}

func importPathMatches(path, requested string) bool {
	path = strings.TrimSpace(path)
	requested = strings.TrimSpace(requested)
	if path == "" || requested == "" {
		return false
	}
	path = strings.NewReplacer("{", "", "}", "", ",", " ", "import ", "", "use ", "", "pub ", "").Replace(path)
	if strings.TrimSpace(path) == requested {
		return true
	}
	// Rust and Java import declarations may contain a qualified name or a
	// grouped use tree. Match only at syntax separators, never within an
	// identifier (for example, "foo" must not match "foobar").
	quoted := regexp.QuoteMeta(requested)
	re := regexp.MustCompile(`(?:^|[./:\s])` + quoted + `(?:$|[./:;\s])`)
	return re.MatchString(path)
}

func FindReferences(db *sql.DB, projectPath, symbol string, limit int, opts QueryOptions) ([]SymbolRecord, error) {
	if symbol == "" || limit <= 0 {
		return []SymbolRecord{}, nil
	}
	declarationRows, err := db.Query(`SELECT f.rel_path, s.start_line FROM symbols s JOIN files f ON f.id=s.file_id WHERE s.root_path=? AND s.name=?`, projectPath, symbol)
	if err != nil {
		return nil, err
	}
	declarations := map[string]struct{}{}
	for declarationRows.Next() {
		var relPath string
		var line int
		if err := declarationRows.Scan(&relPath, &line); err != nil {
			declarationRows.Close()
			return nil, err
		}
		declarations[fmt.Sprintf("%s:%d", relPath, line)] = struct{}{}
	}
	if err := declarationRows.Err(); err != nil {
		declarationRows.Close()
		return nil, err
	}
	declarationRows.Close()
	files, err := GetIndexedFiles(db, projectPath)
	if err != nil {
		return nil, err
	}
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(symbol) + `\b`)
	out := []SymbolRecord{}
	for _, f := range files {
		if opts.AllowFile != nil && !opts.AllowFile(f.RelPath) {
			continue
		}
		b, err := GetIndexedSource(db, projectPath, f.RelPath)
		if err != nil {
			return nil, err
		}
		type candidate struct {
			lineIndex int
			text      string
			matches   [][]int
			offset    int
		}
		candidates := []candidate{}
		offset := 0
		for i, line := range strings.Split(string(b), "\n") {
			if matches := re.FindAllStringIndex(line, -1); len(matches) > 0 {
				if _, isDeclaration := declarations[fmt.Sprintf("%s:%d", f.RelPath, i+1)]; !isDeclaration {
					candidates = append(candidates, candidate{lineIndex: i, text: line, matches: matches, offset: offset})
				}
			}
			offset += len(line) + 1
		}
		if len(candidates) == 0 {
			continue
		}
		comments := commentRanges(b, f.Language)
		for _, cand := range candidates {
			hasCodeMatch := len(comments) == 0
			if !hasCodeMatch {
				for _, match := range cand.matches {
					if !inAnyRange(cand.offset+match[0], cand.offset+match[1], comments) {
						hasCodeMatch = true
						break
					}
				}
			}
			if !hasCodeMatch {
				continue
			}
			out = append(out, SymbolRecord{RelPath: f.RelPath, Name: symbol, Kind: "text_match", StartLine: cand.lineIndex + 1, EndLine: cand.lineIndex + 1, Signature: boundedText(cand.text), Language: f.Language, Evidence: "line text match; comments and declarations are skipped"})
			if len(out) >= limit {
				return out, nil
			}
		}
	}
	return out, nil
}

func commentRanges(source []byte, lang string) [][2]int {
	language, ok := importerLanguage(lang)
	if !ok {
		return nil
	}
	parser := sitter.NewParser()
	defer parser.Close()
	parser.SetLanguage(language)
	tree, err := parser.ParseCtx(context.Background(), nil, source)
	if err != nil {
		return nil
	}
	defer tree.Close()
	ranges := [][2]int{}
	var walk func(*sitter.Node)
	walk = func(node *sitter.Node) {
		if node == nil {
			return
		}
		if strings.Contains(node.Type(), "comment") {
			ranges = append(ranges, [2]int{int(node.StartByte()), int(node.EndByte())})
			return
		}
		for i := 0; i < int(node.NamedChildCount()); i++ {
			walk(node.NamedChild(i))
		}
	}
	walk(tree.RootNode())
	return ranges
}

func inAnyRange(start, end int, ranges [][2]int) bool {
	for _, r := range ranges {
		if start >= r[0] && end <= r[1] {
			return true
		}
	}
	return false
}

func rustUseStatements(source string) []rustUseStatement {
	lines := strings.Split(source, "\n")
	statements := []rustUseStatement{}
	current := strings.Builder{}
	startLine := 0

	for i, line := range lines {
		if startLine == 0 {
			if !rustUseStartRE.MatchString(line) {
				continue
			}
			startLine = i + 1
		}
		if current.Len() > 0 {
			current.WriteByte(' ')
		}
		current.WriteString(strings.TrimSpace(line))
		if !strings.Contains(line, ";") {
			continue
		}

		statement := strings.TrimSpace(current.String())
		if match := rustUseRE.FindStringSubmatch(statement); len(match) > 3 && strings.TrimSpace(match[3]) != "" {
			statements = append(statements, rustUseStatement{Module: strings.TrimSpace(match[3]), Signature: statement, StartLine: startLine})
		}
		current.Reset()
		startLine = 0
	}

	return statements
}

func importedModules(line string) []string {
	out := []string{}
	for _, m := range importRE.FindAllStringSubmatch(line, -1) {
		mod := ""
		if len(m) > 1 && m[1] != "" {
			mod = m[1]
		} else if len(m) > 2 {
			mod = m[2]
		}
		if mod != "" {
			out = append(out, mod)
		}
	}
	return out
}

func escapeLike(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `%`, `\%`)
	return strings.ReplaceAll(value, `_`, `\_`)
}

func boundedText(value string) string {
	value = strings.TrimSpace(strings.Join(strings.Fields(value), " "))
	const maxRunes = 320
	runes := []rune(value)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes-3]) + "..."
	}
	return value
}

func migrate(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS projects (
			root_path TEXT PRIMARY KEY,
			index_version TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			language_set TEXT NOT NULL DEFAULT '',
			language_scope TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS files (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			root_path TEXT NOT NULL,
			rel_path TEXT NOT NULL,
			language TEXT NOT NULL DEFAULT '',
			content_hash TEXT NOT NULL DEFAULT '',
			mtime_ns INTEGER NOT NULL DEFAULT 0,
			size_bytes INTEGER NOT NULL DEFAULT 0,
			indexed_at TEXT NOT NULL DEFAULT '',
			source_text BLOB,
			UNIQUE(root_path, rel_path)
		)`,
		`CREATE TABLE IF NOT EXISTS symbols (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			root_path TEXT NOT NULL,
			file_id INTEGER,
			name TEXT NOT NULL,
			kind TEXT NOT NULL,
			signature TEXT NOT NULL DEFAULT '',
			start_line INTEGER NOT NULL DEFAULT 0,
			start_col INTEGER NOT NULL DEFAULT 0,
			end_line INTEGER NOT NULL DEFAULT 0,
			end_col INTEGER NOT NULL DEFAULT 0,
			exported INTEGER NOT NULL DEFAULT 0,
			visibility TEXT NOT NULL DEFAULT '',
			doc TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS relations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			root_path TEXT NOT NULL,
			from_symbol_id INTEGER,
			to_symbol_id INTEGER,
			type TEXT NOT NULL,
			call_site_line INTEGER NOT NULL DEFAULT 0,
			target_name TEXT NOT NULL DEFAULT '',
			snippet TEXT NOT NULL DEFAULT '',
			resolution TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS index_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			root_path TEXT NOT NULL,
			mode TEXT NOT NULL,
			started_at TEXT NOT NULL,
			ended_at TEXT NOT NULL,
			files_scanned INTEGER NOT NULL DEFAULT 0,
			files_indexed INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL,
			error TEXT NOT NULL DEFAULT ''
		)`,
	}

	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate schema: %w", err)
		}
	}
	for _, col := range []struct{ table, name, definition string }{
		{"projects", "language_scope", "TEXT NOT NULL DEFAULT ''"},
		{"files", "source_text", "BLOB"},
		{"relations", "call_site_line", "INTEGER NOT NULL DEFAULT 0"},
		{"relations", "call_site_column", "INTEGER NOT NULL DEFAULT 0"},
		{"relations", "target_name", "TEXT NOT NULL DEFAULT ''"},
		{"relations", "snippet", "TEXT NOT NULL DEFAULT ''"},
		{"relations", "resolution", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := ensureColumn(db, col.table, col.name, col.definition); err != nil {
			return err
		}
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS relations_call_target ON relations(root_path, type, target_name, call_site_line)`); err != nil {
		return fmt.Errorf("create relation index: %w", err)
	}

	return nil
}

func ensureColumn(db *sql.DB, table, column, definition string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &defaultValue, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if found {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + definition); err != nil {
		return fmt.Errorf("add %s.%s: %w", table, column, err)
	}
	return nil
}

func joinCSV(items []string) string {
	if len(items) == 0 {
		return ""
	}
	out := items[0]
	for i := 1; i < len(items); i++ {
		out += "," + items[i]
	}
	return out
}

func splitCSV(s string) []string {
	if s == "" {
		return []string{}
	}
	parts := []string{}
	cur := ""
	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			if cur != "" {
				parts = append(parts, cur)
			}
			cur = ""
			continue
		}
		cur += string(s[i])
	}
	if cur != "" {
		parts = append(parts, cur)
	}
	return parts
}
