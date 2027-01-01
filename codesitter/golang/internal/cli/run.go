package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/derekhawker/codesitter/internal/indexer"
	"github.com/derekhawker/codesitter/internal/model"
	"github.com/derekhawker/codesitter/internal/store"
)

const (
	ExitOK            = 0
	ExitError         = 1
	ExitForceRequired = 2
	ExitInvalidInput  = 3
	ExitLocked        = 4
	ExitNotIndexed    = 5
	defaultQueryLimit = 20
	maxQueryLimit     = 200
	maxQueryContext   = 20
)

func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return ExitInvalidInput
	}

	cmd := args[0]
	switch cmd {
	case "help", "--help", "-h":
		printUsage(stdout)
		return ExitOK
	case "index":
		return runIndex(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "query":
		return runQuery(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command: %s\n", cmd)
		printUsage(stderr)
		return ExitInvalidInput
	}
}

func runIndex(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("index", flag.ContinueOnError)
	fs.SetOutput(stderr)

	pathFlag := fs.String("path", "", "project path")
	forceFlag := fs.Bool("force", false, "required to run indexing")
	jsonFlag := fs.Bool("json", false, "output as JSON")
	langFlag := fs.String("lang", "", "languages to index (js, ts, tsx, go, java, rust, css, scss, sass)")
	var filePaths, deletedPaths stringListFlag
	fs.Var(&filePaths, "file", "changed file path relative to project root; repeat for multiple files; omit for full reconciliation")
	fs.Var(&deletedPaths, "deleted", "deleted file path relative to project root; repeat for multiple files")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitInvalidInput
	}
	langs := parseLangs(*langFlag)
	if err := indexer.ValidateLanguages(langs); err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}
	languageScope := indexer.LanguageNames(langs)
	if err := validateRelativePaths(append(append([]string{}, filePaths...), deletedPaths...)); err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}
	filePaths = normalizeRelativePaths(filePaths)
	deletedPaths = normalizeRelativePaths(deletedPaths)
	deletedSet := make(map[string]struct{}, len(deletedPaths))
	for _, path := range deletedPaths {
		deletedSet[path] = struct{}{}
	}
	for _, path := range filePaths {
		if _, alsoDeleted := deletedSet[path]; alsoDeleted {
			writeErr(stderr, fmt.Sprintf("path %q cannot be both changed and deleted", path))
			return ExitInvalidInput
		}
	}

	if *pathFlag == "" {
		writeErr(stderr, "index requires --path")
		return ExitInvalidInput
	}

	absPath, err := filepath.Abs(*pathFlag)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}

	if !*forceFlag {
		resp := model.IndexResponse{
			Envelope: model.Envelope{
				OK:      false,
				Command: "index",
				Path:    absPath,
				Message: "Indexing can take a while on large repositories and may use significant CPU. Re-run with --force to proceed.",
				Error:   &model.ErrDetail{Code: "FORCE_REQUIRED"},
			},
			Started:       false,
			RequiresForce: true,
		}
		return writeAndExit(stdout, stderr, *jsonFlag, resp, ExitForceRequired)
	}
	start := time.Now()

	if _, err := os.Stat(absPath); err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}

	lock, err := store.AcquireLock(absPath)
	if err != nil {
		if err == store.ErrLocked {
			resp := model.IndexResponse{
				Envelope: model.Envelope{OK: false, Command: "index", Path: absPath, Message: "Index is already running.", Error: &model.ErrDetail{Code: "LOCKED"}},
				Started:  false,
			}
			return writeAndExit(stdout, stderr, *jsonFlag, resp, ExitLocked)
		}
		writeErr(stderr, err.Error())
		return ExitError
	}
	defer lock.Release()

	db, err := store.Open(absPath)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	defer db.Close()

	targeted := len(filePaths)+len(deletedPaths) > 0
	hasIndex, err := store.HasIndex(db, absPath)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	previousRecords, err := store.GetIndexedFiles(db, absPath)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	var previous map[string]store.FileRecord
	if hasIndex {
		summary, summaryErr := store.GetIndexSummary(db, absPath)
		if summaryErr != nil {
			writeErr(stderr, summaryErr.Error())
			return ExitError
		}
		if targeted && (summary.Version != store.CurrentIndexVersion || len(previousRecords) == 0) {
			writeErr(stderr, "targeted updates require a usable index; run index --force without --file/--deleted to reconcile the full project")
			return ExitInvalidInput
		}
		if targeted {
			languageScope = summary.LanguageScope
			if len(langs) > 0 {
				scopedLanguages := make(map[string]struct{}, len(languageScope))
				for _, language := range languageScope {
					scopedLanguages[language] = struct{}{}
				}
				for _, language := range indexer.LanguageNames(langs) {
					if _, allowed := scopedLanguages[language]; !allowed {
						writeErr(stderr, fmt.Sprintf("targeted language %q is outside existing index scope; run a full reconciliation to change scope", language))
						return ExitInvalidInput
					}
				}
			}
		}
		if summary.Version == store.CurrentIndexVersion {
			previous = make(map[string]store.FileRecord, len(previousRecords))
			for _, record := range previousRecords {
				previous[record.RelPath] = record
			}
		}
	} else if targeted {
		writeErr(stderr, "targeted updates require an existing index; run index --force without --file/--deleted to reconcile the full project")
		return ExitNotIndexed
	}
	scanLangs := langs
	if targeted && len(scanLangs) == 0 {
		scanLangs = languageScope
	}
	scanResult, err := indexer.Scan(indexer.Options{RootPath: absPath, Langs: scanLangs, Paths: filePaths, Targeted: targeted, Previous: previous})
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	var filesIndexed int
	if targeted {
		filesIndexed, err = store.UpdateFiles(db, absPath, scanResult.Files, deletedPaths)
	} else {
		filesIndexed, err = store.SyncFiles(db, absPath, scanResult.Files)
	}
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	filesDeleted := 0
	if targeted {
		existing := make(map[string]struct{}, len(previousRecords))
		for _, record := range previousRecords {
			existing[record.RelPath] = struct{}{}
		}
		for _, path := range deletedPaths {
			if _, ok := existing[path]; ok {
				filesDeleted++
			}
		}
	} else {
		present := make(map[string]struct{}, len(scanResult.Files))
		for _, record := range scanResult.Files {
			present[record.RelPath] = struct{}{}
		}
		filesDeleted = 0
		for _, previous := range previousRecords {
			if _, exists := present[previous.RelPath]; !exists {
				filesDeleted++
			}
		}
	}
	if len(scanResult.Symbols) > 0 {
		if err := store.ReplaceSymbolsForFiles(db, absPath, scanResult.Symbols); err != nil {
			writeErr(stderr, err.Error())
			return ExitError
		}
	}
	changedPaths := append([]string{}, scanResult.ChangedPaths...)
	changedPaths = append(changedPaths, deletedPaths...)
	if err := store.RecomputeRelations(db, absPath, scanResult.Calls, changedPaths); err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	allIndexedFiles, err := store.GetIndexedFiles(db, absPath)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	langs = store.LanguageSetFromFiles(allIndexedFiles)
	usable := len(allIndexedFiles) > 0
	mode := "full"
	if targeted {
		mode = "targeted"
	}
	stats := store.IndexStats{FilesScanned: scanResult.FilesScanned, FilesIndexed: filesIndexed}
	if err := store.RecordIndex(db, absPath, langs, languageScope, mode, stats); err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	durationMS := time.Since(start).Milliseconds()

	resp := model.IndexResponse{
		Envelope: model.Envelope{
			OK:      true,
			Command: "index",
			Path:    absPath,
			Message: "Index completed.",
		},
		Started:       true,
		RequiresForce: false,
		Usable:        usable,
		LanguageSet:   langs,
		LanguageScope: languageScope,
		Coverage:      "all supported files in these languages, excluding standard dependency/cache/generated directories",
		Mode:          mode,
		Stats: &model.IndexStats{
			FilesScanned: stats.FilesScanned, FilesChanged: stats.FilesIndexed, FilesParsed: len(scanResult.Symbols), FilesDeleted: filesDeleted, DurationMS: durationMS,
			SkippedDirectoryCount: scanResult.SkippedDirectoryCount, SkippedDirectories: scanResult.SkippedDirectories,
		},
	}
	if !usable {
		resp.Message = "Index completed, but no supported source files were found; queries require a usable index."
	}
	return writeAndExit(stdout, stderr, *jsonFlag, resp, ExitOK)
}

func runStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)

	pathFlag := fs.String("path", "", "project path")
	jsonFlag := fs.Bool("json", false, "output as JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitInvalidInput
	}
	if *pathFlag == "" {
		writeErr(stderr, "status requires --path")
		return ExitInvalidInput
	}
	absPath, err := filepath.Abs(*pathFlag)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}

	if _, err := os.Stat(absPath); err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}

	db, err := store.Open(absPath)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	defer db.Close()

	summary, err := store.GetSummary(db, absPath)
	if err == store.ErrNotIndexed {
		detected, detectErr := store.DetectSourceLanguages(absPath)
		if detectErr != nil {
			writeErr(stderr, detectErr.Error())
			return ExitError
		}
		missing := sortedLanguageNames(detected)
		recovery := buildRecoveryCommand(absPath, missing)
		resp := model.StatusResponse{
			Envelope:         model.Envelope{OK: true, Command: "status", Path: absPath, Message: "No index found yet. Run: " + recovery},
			Indexed:          false,
			CoverageComplete: false,
			MissingLanguages: missing,
			RecoveryCommand:  recovery,
		}
		return writeAndExit(stdout, stderr, *jsonFlag, resp, ExitOK)
	}
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}

	missing := summary.MissingLanguages
	usable := summary.FileCount > 0 && summary.Version == store.CurrentIndexVersion && len(missing) == 0
	coverageComplete := len(missing) == 0
	recovery := ""
	if len(missing) > 0 {
		needed := unionLanguages(summary.LanguageScope, summary.LanguageSet, missing)
		recovery = buildRecoveryCommand(absPath, needed)
	}
	coverage := "all supported files in selected languages, excluding standard dependency/cache/generated directories"
	if len(missing) > 0 {
		coverage = "incomplete: supported source files on disk are not indexed for: " + strings.Join(missing, ", ")
	}
	message := "Index exists and covers indexed files."
	if summary.Version != store.CurrentIndexVersion {
		message = "Index requires a full reconciliation before its results are trustworthy."
	} else if summary.FileCount == 0 {
		message = "Index exists but has no supported files; run a full reconciliation after selecting a supported language."
	} else if len(missing) > 0 {
		message = fmt.Sprintf("Index coverage is incomplete; supported source files on disk are not indexed for: %s. Run: %s", strings.Join(missing, ", "), recovery)
	}
	if len(missing) > 0 && !(summary.Version == store.CurrentIndexVersion && summary.FileCount > 0) {
		message = strings.TrimSuffix(message, ".") + fmt.Sprintf(". Missing languages: %s. Run: %s", strings.Join(missing, ", "), recovery)
	}
	resp := model.StatusResponse{
		Envelope: model.Envelope{
			OK:      true,
			Command: "status",
			Path:    absPath,
			Message: message,
		},
		Indexed: true,
		Index: &model.IndexMeta{
			Version:                summary.Version,
			CreatedAt:              summary.CreatedAt.Format(time.RFC3339),
			UpdatedAt:              summary.UpdatedAt.Format(time.RFC3339),
			LastFullReconciliation: formatTime(summary.LastFullReconciliation),
			LastTargetedUpdate:     formatTime(summary.LastTargetedUpdate),
			LanguageSet:            summary.LanguageSet,
			LanguageScope:          summary.LanguageScope,
			FileCount:              summary.FileCount,
			SymbolCount:            summary.SymbolCount,
			RelationCount:          summary.RelationCount,
			Usable:                 usable,
			Coverage:               coverage,
		},
		Freshness: &model.Freshness{
			StaleFiles: summary.StaleFiles, DeletedFiles: summary.DeletedFiles, NewFiles: summary.NewFiles,
			NeedsReindex: !usable || summary.StaleFiles > 0 || summary.DeletedFiles > 0 || summary.NewFiles > 0,
			CheckMethod:  "filesystem metadata and supported-file path scan",
			Limitations:  []string{"same-size content changes with preserved modification time may not be detected until full reconciliation"},
		},
		CoverageComplete: coverageComplete,
		MissingLanguages: missing,
		RecoveryCommand:  recovery,
	}

	return writeAndExit(stdout, stderr, *jsonFlag, resp, ExitOK)
}

func sortedLanguageNames(counts map[string]int) []string {
	names := make([]string, 0, len(counts))
	for language := range counts {
		names = append(names, language)
	}
	sort.Strings(names)
	return names
}

func unionLanguages(groups ...[]string) []string {
	seen := map[string]struct{}{}
	for _, group := range groups {
		for _, language := range group {
			if language != "" {
				seen[language] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(seen))
	for language := range seen {
		names = append(names, language)
	}
	sort.Strings(names)
	return names
}

func buildRecoveryCommand(projectPath string, languages []string) string {
	command := "codesitter index --path " + shellQuote(filepath.ToSlash(projectPath)) + " --force"
	names := unionLanguages(languages)
	if len(names) > 0 {
		command += " --lang " + strings.Join(names, ",")
	}
	return command
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	if !strings.ContainsAny(value, " \t\n'\"\\$`") {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.Format(time.RFC3339)
}

func runQuery(args []string, stdout, stderr io.Writer) int {
	startedAt := time.Now()
	if len(args) == 0 {
		writeErr(stderr, "query requires an intent")
		printQueryUsage(stderr)
		return ExitInvalidInput
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		printQueryUsage(stdout)
		return ExitOK
	}

	intent := args[0]
	if !validIntent(intent) {
		fmt.Fprintf(stderr, "invalid intent %q\n\n", intent)
		printQueryUsage(stderr)
		return ExitInvalidInput
	}
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	pathFlag := fs.String("path", "", "project path")
	jsonFlag := fs.Bool("json", false, "output as JSON")
	limitFlag := fs.Int("limit", defaultQueryLimit, "max results per query (1-200)")
	contextFlag := fs.Int("context", 0, "lines of source context around each result (0-20)")
	excludeTestsFlag := fs.Bool("exclude-tests", false, "exclude test files from results")
	var symbolFlags, fileFlags, moduleFlags, globFlags stringListFlag
	fs.Var(&symbolFlags, "symbol", "symbol name; repeat for multiple queries")
	fs.Var(&fileFlags, "file", "file path; repeat for multiple queries")
	fs.Var(&moduleFlags, "module", "module name; repeat for multiple queries")
	fs.Var(&globFlags, "glob", "filter result files by glob; repeatable; prefix ! excludes")

	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printQueryUsage(stdout)
			return ExitOK
		}
		return ExitInvalidInput
	}
	if *limitFlag <= 0 || *limitFlag > maxQueryLimit {
		writeErr(stderr, "query --limit must be between 1 and 200")
		return ExitInvalidInput
	}
	if *contextFlag < 0 || *contextFlag > maxQueryContext {
		writeErr(stderr, "query --context must be between 0 and 20")
		return ExitInvalidInput
	}
	filter, err := newPathFilter(*excludeTestsFlag, globFlags)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}
	queryOptions := store.QueryOptions{AllowFile: filter.allows}
	var operands []string
	var queryErr error
	switch intent {
	case "find_declarations", "find_references", "find_callers", "find_callees":
		operands, queryErr = cleanQueryOperands(symbolFlags)
		if queryErr != nil || len(operands) == 0 {
			writeErr(stderr, intent+" requires --symbol")
			return ExitInvalidInput
		}
	case "get_file_outline":
		operands, queryErr = cleanQueryOperands(fileFlags)
		if queryErr != nil || len(operands) == 0 {
			writeErr(stderr, "get_file_outline requires --file")
			return ExitInvalidInput
		}
		if err := validateRelativePaths(operands); err != nil {
			writeErr(stderr, err.Error())
			return ExitInvalidInput
		}
		for i, operand := range operands {
			operands[i] = filepath.ToSlash(filepath.Clean(filepath.FromSlash(operand)))
		}
	case "find_importers":
		operands, queryErr = cleanQueryOperands(moduleFlags)
		if queryErr != nil || len(operands) == 0 {
			writeErr(stderr, "find_importers requires --module")
			return ExitInvalidInput
		}
	}
	if *pathFlag == "" {
		writeErr(stderr, "query requires --path")
		return ExitInvalidInput
	}
	absPath, err := filepath.Abs(*pathFlag)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}

	if _, err := os.Stat(absPath); err != nil {
		writeErr(stderr, err.Error())
		return ExitInvalidInput
	}

	db, err := store.Open(absPath)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	defer db.Close()

	hasIndex, err := store.HasIndex(db, absPath)
	if err != nil {
		writeErr(stderr, err.Error())
		return ExitError
	}
	if !hasIndex {
		resp := model.QueryResponse{
			Envelope: model.Envelope{
				OK:      false,
				Command: "query",
				Path:    absPath,
				Message: "Project is not indexed. Run index --force first.",
				Error:   &model.ErrDetail{Code: "NOT_INDEXED"},
			},
			Intent:  intent,
			Results: []model.QueryResult{},
			Meta:    model.QueryMeta{Limit: *limitFlag, Returned: 0},
		}
		return writeAndExit(stdout, stderr, *jsonFlag, resp, ExitNotIndexed)
	}
	summary, summaryErr := store.GetIndexSummary(db, absPath)
	if summaryErr != nil {
		writeErr(stderr, summaryErr.Error())
		return ExitError
	}
	if summary.Version != store.CurrentIndexVersion || summary.FileCount == 0 {
		resp := model.QueryResponse{
			Envelope: model.Envelope{OK: false, Command: "query", Path: absPath, Message: "Index is not usable; run a full reconciliation with index --force.", Error: &model.ErrDetail{Code: "FULL_RECONCILIATION_REQUIRED"}},
			Intent:   intent, Results: []model.QueryResult{}, Meta: model.QueryMeta{Limit: *limitFlag, Returned: 0, IndexVersion: summary.Version},
		}
		return writeAndExit(stdout, stderr, *jsonFlag, resp, ExitNotIndexed)
	}
	queryLimit := *limitFlag + 1

	results := []model.QueryResult{}
	groups := make([]model.QueryGroup, 0, len(operands))
	hasMore := false
	relation := "declares"
	switch intent {
	case "find_declarations", "get_file_outline":
		relation = "declares"
	case "find_references":
		relation = "references"
	case "find_callers", "find_callees":
		relation = "calls"
	case "find_importers":
		relation = "imports"
	}
	for _, operand := range operands {
		var batch []model.QueryResult
		switch intent {
		case "find_declarations":
			decls, qErr := store.FindDeclarations(db, absPath, operand, queryLimit, queryOptions)
			if qErr != nil {
				writeErr(stderr, qErr.Error())
				return ExitError
			}
			batch = toQueryResults(decls)
		case "find_references":
			refs, qErr := store.FindReferences(db, absPath, operand, queryLimit, queryOptions)
			if qErr != nil {
				writeErr(stderr, qErr.Error())
				return ExitError
			}
			batch = toQueryResults(refs)
		case "find_callers":
			callers, qErr := store.FindCallers(db, absPath, operand, queryLimit, queryOptions)
			if qErr != nil {
				writeErr(stderr, qErr.Error())
				return ExitError
			}
			batch = toCallQueryResults(callers, true)
		case "find_callees":
			callees, qErr := store.FindCallees(db, absPath, operand, queryLimit, queryOptions)
			if qErr != nil {
				writeErr(stderr, qErr.Error())
				return ExitError
			}
			batch = toCallQueryResults(callees, false)
		case "get_file_outline":
			outline, qErr := store.FileOutline(db, absPath, operand, queryLimit, queryOptions)
			if qErr != nil {
				writeErr(stderr, qErr.Error())
				return ExitError
			}
			batch = toQueryResults(outline)
		case "find_importers":
			importers, qErr := store.FindImporters(db, absPath, operand, queryLimit, queryOptions)
			if qErr != nil {
				writeErr(stderr, qErr.Error())
				return ExitError
			}
			batch = toQueryResults(importers)
		}
		operandHasMore := len(batch) > *limitFlag
		if operandHasMore {
			batch = batch[:*limitFlag]
			hasMore = true
		}
		for i := range batch {
			batch[i].Query = operand
		}
		results = append(results, batch...)
		groups = append(groups, model.QueryGroup{Query: operand, Returned: len(batch), HasMore: operandHasMore})
	}
	setRelation(results, relation)
	if *contextFlag > 0 {
		if err := attachContext(db, absPath, results, *contextFlag); err != nil {
			writeErr(stderr, err.Error())
			return ExitError
		}
	}
	warnings := []string{}
	if summary.LastTargetedUpdate.After(summary.LastFullReconciliation) {
		warnings = append(warnings, "Only caller-reported paths were updated since the last full reconciliation; other changes were not checked.")
	}
	switch intent {
	case "find_references":
		warnings = append(warnings, "Reference matches are based on line text; comments and declaration lines are skipped, but strings may match and syntax-spanning references may be missed.")
	case "find_importers":
		warnings = append(warnings, "Importer matches are heuristic text matches; imports are not resolved structurally.")
	case "find_callers", "find_callees":
		warnings = append(warnings, "Call relationships use syntax call sites and same-name matching, not semantic resolution.")
	}

	resp := model.QueryResponse{
		Envelope: model.Envelope{
			OK:      true,
			Command: "query",
			Path:    absPath,
			Message: "Query complete.",
		},
		Intent:  intent,
		Results: results,
		Meta: model.QueryMeta{
			Limit:        *limitFlag,
			Returned:     len(results),
			IndexVersion: summary.Version,
			DurationMS:   time.Since(startedAt).Milliseconds(),
			HasMore:      hasMore,
			Queries:      groups,
			Warnings:     warnings,
		},
	}

	return writeAndExit(stdout, stderr, *jsonFlag, resp, ExitOK)
}

func cleanQueryOperands(values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, value := range values {
		operand := strings.TrimSpace(value)
		if operand == "" {
			return nil, fmt.Errorf("query operand must not be empty")
		}
		if _, duplicate := seen[operand]; duplicate {
			continue
		}
		seen[operand] = struct{}{}
		out = append(out, operand)
	}
	return out, nil
}

func parseLangs(raw string) []string {
	if raw == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

type stringListFlag []string

func (f *stringListFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *stringListFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

func validateRelativePaths(paths []string) error {
	for _, path := range paths {
		clean := filepath.Clean(filepath.FromSlash(path))
		if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("index file paths must be relative to project root: %q", path)
		}
	}
	return nil
}

func normalizeRelativePaths(paths []string) stringListFlag {
	out := make(stringListFlag, 0, len(paths))
	for _, path := range paths {
		out = append(out, filepath.ToSlash(filepath.Clean(filepath.FromSlash(path))))
	}
	return out
}

func validIntent(intent string) bool {
	switch intent {
	case "find_declarations", "find_references", "find_callers", "find_callees", "get_file_outline", "find_importers":
		return true
	default:
		return false
	}
}

func toQueryResults(items []store.SymbolRecord) []model.QueryResult {
	out := make([]model.QueryResult, 0, len(items))
	for _, it := range items {
		out = append(out, model.QueryResult{
			SymbolID:  fmt.Sprintf("%s:%s:%d", it.RelPath, it.Name, it.StartLine),
			Name:      it.Name,
			Kind:      it.Kind,
			File:      it.RelPath,
			StartLine: it.StartLine,
			EndLine:   it.EndLine,
			Signature: boundText(it.Signature),
			Relation:  "declares",
			Language:  it.Language,
			Evidence:  it.Evidence,
		})
	}
	return out
}

func boundText(value string) string {
	value = strings.TrimSpace(strings.Join(strings.Fields(value), " "))
	const maxRunes = 320
	runes := []rune(value)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes-3]) + "..."
	}
	return value
}

func toCallQueryResults(items []store.CallSiteRecord, callers bool) []model.QueryResult {
	out := make([]model.QueryResult, 0, len(items))
	for _, item := range items {
		result := model.QueryResult{
			File:           item.RelPath,
			Snippet:        item.Snippet,
			Language:       item.Language,
			Caller:         item.CallerName,
			Callee:         item.CalleeName,
			CallSiteLine:   item.CallSiteLine,
			CallSiteColumn: item.CallSiteColumn,
			Resolution:     item.Resolution,
			Relation:       "calls",
		}
		if callers {
			result.SymbolID = fmt.Sprintf("%s:%s:%d", item.RelPath, item.CallerName, item.CallerStartLine)
			result.Name = item.CallerName
			result.Kind = item.CallerKind
			result.StartLine = item.CallerStartLine
			result.EndLine = item.CallerEndLine
		} else {
			result.Name = item.CalleeName
			result.Kind = "call"
			result.StartLine = item.CallSiteLine
			result.EndLine = item.CallSiteLine
		}
		out = append(out, result)
	}
	return out
}

func setRelation(items []model.QueryResult, relation string) {
	for i := range items {
		items[i].Relation = relation
	}
}

func writeAndExit(stdout, stderr io.Writer, asJSON bool, value any, code int) int {
	if err := writeOutput(stdout, asJSON, value); err != nil {
		_, _ = fmt.Fprintf(stderr, "write output: %v\n", err)
		return ExitError
	}
	return code
}

func writeOutput(w io.Writer, asJSON bool, v any) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}

	switch t := v.(type) {
	case model.IndexResponse:
		if _, err := fmt.Fprintf(w, "%s\n", t.Message); err != nil {
			return err
		}
		if t.Stats != nil {
			if _, err := fmt.Fprintf(w, "Detected languages: %s; selected languages: %s; coverage: %s\n", strings.Join(t.LanguageSet, ", "), strings.Join(t.LanguageScope, ", "), t.Coverage); err != nil {
				return err
			}
			_, err := fmt.Fprintf(w, "Mode: %s; files scanned: %d; files changed: %d; files parsed: %d; files deleted: %d; duration: %dms\n", t.Mode, t.Stats.FilesScanned, t.Stats.FilesChanged, t.Stats.FilesParsed, t.Stats.FilesDeleted, t.Stats.DurationMS)
			if err != nil {
				return err
			}
			if t.Stats.SkippedDirectoryCount > 0 {
				_, err = fmt.Fprintf(w, "Skipped %d standard dependency/cache/generated directories: %s\n", t.Stats.SkippedDirectoryCount, strings.Join(t.Stats.SkippedDirectories, ", "))
			}
			return err
		}
	case model.StatusResponse:
		if _, err := fmt.Fprintf(w, "%s\n", t.Message); err != nil {
			return err
		}
		if t.Index != nil {
			if _, err := fmt.Fprintf(w, "Detected languages: %s; selected languages: %s; files: %d; symbols: %d; relations: %d\nCoverage: %s\n", strings.Join(t.Index.LanguageSet, ", "), strings.Join(t.Index.LanguageScope, ", "), t.Index.FileCount, t.Index.SymbolCount, t.Index.RelationCount, t.Index.Coverage); err != nil {
				return err
			}
			if t.Index.LastFullReconciliation != "" {
				if _, err := fmt.Fprintf(w, "Last full reconciliation: %s\n", t.Index.LastFullReconciliation); err != nil {
					return err
				}
			}
			if t.Index.LastTargetedUpdate != "" {
				if _, err := fmt.Fprintf(w, "Last targeted update: %s\n", t.Index.LastTargetedUpdate); err != nil {
					return err
				}
			}
		}
		if len(t.MissingLanguages) > 0 {
			if _, err := fmt.Fprintf(w, "Missing languages: %s\n", strings.Join(t.MissingLanguages, ", ")); err != nil {
				return err
			}
		}
		if t.RecoveryCommand != "" {
			if _, err := fmt.Fprintf(w, "Recovery: %s\n", t.RecoveryCommand); err != nil {
				return err
			}
		}
		if t.Freshness != nil {
			_, err := fmt.Fprintf(w, "Freshness check (%s): %d changed, %d deleted, %d new; needs reindex: %t\n", t.Freshness.CheckMethod, t.Freshness.StaleFiles, t.Freshness.DeletedFiles, t.Freshness.NewFiles, t.Freshness.NeedsReindex)
			if err != nil {
				return err
			}
			for _, limitation := range t.Freshness.Limitations {
				if _, err := fmt.Fprintf(w, "Limitation: %s\n", limitation); err != nil {
					return err
				}
			}
		}
	case model.QueryResponse:
		if !t.OK {
			if t.Message != "" {
				if _, err := fmt.Fprintln(w, t.Message); err != nil {
					return err
				}
			}
			return nil
		}
		byQuery := map[string][]model.QueryResult{}
		for _, result := range t.Results {
			byQuery[result.Query] = append(byQuery[result.Query], result)
		}
		groups := t.Meta.Queries
		if len(groups) == 0 {
			groups = []model.QueryGroup{{Query: "", Returned: len(t.Results), HasMore: t.Meta.HasMore}}
		}
		for _, group := range groups {
			groupResults := byQuery[group.Query]
			header := t.Intent
			if group.Query != "" {
				header += " " + group.Query
			}
			if _, err := fmt.Fprintf(w, "%s: %s%s\n", header, resultCount(len(groupResults)), resultKindsSuffix(groupResults)); err != nil {
				return err
			}
			for _, result := range groupResults {
				for _, contextLine := range result.ContextBefore {
					if _, err := fmt.Fprintf(w, "%s-%d- %s\n", result.File, contextLine.Line, contextLine.Text); err != nil {
						return err
					}
				}
				if _, err := fmt.Fprintf(w, "%s:%d: %s\n", result.File, queryResultLine(result), resultText(result)); err != nil {
					return err
				}
				for _, contextLine := range result.ContextAfter {
					if _, err := fmt.Fprintf(w, "%s-%d- %s\n", result.File, contextLine.Line, contextLine.Text); err != nil {
						return err
					}
				}
			}
		}
		if t.Meta.HasMore {
			if _, err := fmt.Fprintln(w, "More results are available; increase --limit to see them."); err != nil {
				return err
			}
		}
		if len(groups) > 1 {
			for _, group := range groups {
				if group.HasMore {
					if _, err := fmt.Fprintf(w, "Query %q has more results; increase --limit or add another query.\n", group.Query); err != nil {
						return err
					}
				}
			}
		}
		for _, warning := range t.Meta.Warnings {
			if _, err := fmt.Fprintf(w, "Warning: %s\n", warning); err != nil {
				return err
			}
		}
	default:
		_, err := fmt.Fprintln(w, "ok")
		return err
	}
	return nil
}

func resultCount(count int) string {
	if count == 1 {
		return "1 result"
	}
	return fmt.Sprintf("%d results", count)
}

func resultKindsSuffix(results []model.QueryResult) string {
	kinds := map[string]struct{}{}
	for _, result := range results {
		if result.Kind != "" {
			kinds[result.Kind] = struct{}{}
		}
	}
	if len(kinds) == 0 {
		return ""
	}
	list := make([]string, 0, len(kinds))
	for kind := range kinds {
		list = append(list, kind)
	}
	sort.Strings(list)
	return " (" + strings.Join(list, ", ") + ")"
}

func resultText(result model.QueryResult) string {
	text := result.Snippet
	if text == "" {
		text = result.Signature
	}
	if text == "" {
		text = result.Name
	}
	if (result.Caller != "" || result.Callee != "") && result.Resolution != "" && result.Resolution != "heuristic_name_match" {
		text += " [" + result.Resolution + "]"
	}
	return text
}

func writeErr(w io.Writer, msg string) {
	fmt.Fprintln(w, msg)
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "codesitter <command> [flags]")
	fmt.Fprintln(w, "commands: index, status, query")
	fmt.Fprintln(w, "query intents: find_declarations, find_references, find_callers, find_callees, get_file_outline, find_importers")
	fmt.Fprintln(w, `Run "codesitter query --help" for query usage and examples.`)
}

func printQueryUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  codesitter query <intent> --path <dir> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Intents (the intent is the first argument; operand flags follow the intent):")
	fmt.Fprintln(w, "  find_declarations  --symbol <name>   Find declarations of a symbol")
	fmt.Fprintln(w, "  find_references    --symbol <name>   Find references to a symbol")
	fmt.Fprintln(w, "  find_callers       --symbol <name>   Find callers of a symbol")
	fmt.Fprintln(w, "  find_callees       --symbol <name>   Find callees of a symbol")
	fmt.Fprintln(w, "  get_file_outline   --file <path>     List symbols in a file")
	fmt.Fprintln(w, "  find_importers     --module <name>   Find files importing a module")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Operand flags are repeatable; each occurrence adds one query to the same command.")
	fmt.Fprintln(w, "JSON results carry a query field and meta.queries lists per-query completeness.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags:")
	fmt.Fprintln(w, "  --path <dir>       Project path (required)")
	fmt.Fprintln(w, "  --limit <n>        Max results per query (default 20, maximum 200)")
	fmt.Fprintln(w, "  --context <n>      Lines of source context around results (0-20, default 0)")
	fmt.Fprintln(w, "  --exclude-tests    Exclude test files such as *_test.go, *.test.*, *.spec.*, tests/")
	fmt.Fprintln(w, "  --glob <pattern>   Filter result files; repeatable; leading ! excludes; matches basename or relative path")
	fmt.Fprintln(w, "  --json             Output as JSON instead of compact file:line:snippet text")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Examples:")
	fmt.Fprintln(w, "  codesitter query find_declarations --path . --symbol Widget")
	fmt.Fprintln(w, "  codesitter query find_declarations --path . --symbol Widget --symbol helper")
	fmt.Fprintln(w, "  codesitter query find_references --path . --symbol Widget --context 2")
	fmt.Fprintln(w, "  codesitter query find_references --path . --symbol Widget --exclude-tests")
	fmt.Fprintln(w, "  codesitter query find_callers --path . --symbol helper --glob 'internal/**/*.go'")
	fmt.Fprintln(w, "  codesitter query find_callees --path . --symbol Widget")
	fmt.Fprintln(w, "  codesitter query get_file_outline --path . --file src/widget.ts")
	fmt.Fprintln(w, "  codesitter query find_importers --path . --module ./utils")
	fmt.Fprintln(w, "  codesitter query find_declarations --path . --symbol Widget --json")
}
