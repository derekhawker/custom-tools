package cli

import (
	"database/sql"
	"strings"

	"github.com/derekhawker/codesitter/internal/model"
	"github.com/derekhawker/codesitter/internal/store"
)

func attachContext(db *sql.DB, projectPath string, results []model.QueryResult, lines int) error {
	if lines <= 0 {
		return nil
	}
	sources := map[string][]string{}
	for i := range results {
		line := queryResultLine(results[i])
		if line <= 0 {
			continue
		}
		sourceLines, ok := sources[results[i].File]
		if !ok {
			source, err := store.GetIndexedSource(db, projectPath, results[i].File)
			if err != nil {
				return err
			}
			sourceLines = strings.Split(string(source), "\n")
			if len(sourceLines) > 0 && sourceLines[len(sourceLines)-1] == "" {
				sourceLines = sourceLines[:len(sourceLines)-1]
			}
			sources[results[i].File] = sourceLines
		}
		before := []model.ContextLine{}
		for n := line - lines; n < line; n++ {
			if n >= 1 && n <= len(sourceLines) {
				before = append(before, model.ContextLine{Line: n, Text: boundContextLine(sourceLines[n-1])})
			}
		}
		after := []model.ContextLine{}
		for n := line + 1; n <= line+lines; n++ {
			if n >= 1 && n <= len(sourceLines) {
				after = append(after, model.ContextLine{Line: n, Text: boundContextLine(sourceLines[n-1])})
			}
		}
		results[i].ContextBefore = before
		results[i].ContextAfter = after
	}
	return nil
}

func boundContextLine(line string) string {
	line = strings.TrimRight(line, "\r")
	runes := []rune(line)
	const maxRunes = 320
	if len(runes) > maxRunes {
		return string(runes[:maxRunes-3]) + "..."
	}
	return line
}

func queryResultLine(result model.QueryResult) int {
	if result.CallSiteLine > 0 {
		return result.CallSiteLine
	}
	return result.StartLine
}
