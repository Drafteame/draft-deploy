//go:build parity

package parity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Row statuses.
const (
	stSame     = "IGUAL"
	stKnown    = "DIFERENTE (conocida)"
	stNew      = "DIFERENTE (NUEVA)"
	stNoAWS    = "SIN AWS"
	stFakeOnly = "SOLO FAKE"
)

// Row is one line of the report: scenario / fact / fake / AWS / expected / equal.
type Row struct {
	Scenario   string `json:"scenario"`
	Assumption string `json:"assumption,omitempty"`
	Key        string `json:"key"`
	Fake       string `json:"fake"`
	AWS        string `json:"aws"`
	Expected   string `json:"expected"`
	Unsure     bool   `json:"expectedUnverified,omitempty"`
	Status     string `json:"status"`
	Note       string `json:"note,omitempty"`
}

var (
	repMu sync.Mutex
	rows  []Row
)

func addRows(rs ...Row) {
	repMu.Lock()
	defer repMu.Unlock()
	rows = append(rows, rs...)
}

func reportDir() string {
	if d := os.Getenv("DRAFT_DEPLOY_PARITY_REPORT_DIR"); d != "" {
		return d
	}
	return "parity-report"
}

func esc(s string) string { return strings.ReplaceAll(s, "|", "\\|") }

// writeReport writes parity-report.json and parity-report.md.
func writeReport(awsRan bool) error {
	repMu.Lock()
	defer repMu.Unlock()
	if len(rows) == 0 {
		return nil
	}
	dir := reportDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	counts := map[string]int{}
	for _, r := range rows {
		counts[r.Status]++
	}
	now := time.Now().UTC().Format(time.RFC3339)
	b, err := json.MarshalIndent(map[string]any{
		"generatedAt": now, "awsHalfRan": awsRan, "counts": counts, "rows": rows,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "parity-report.json"), b, 0o644); err != nil {
		return err
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Reporte de paridad del fake de Lambda\n\nGenerado: %s. Mitad AWS ejecutada: %v.\n\n", now, awsRan)
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&md, "- %s: %d\n", k, counts[k])
	}
	md.WriteString("\n| Escenario | Supuesto que sostiene | Hecho | Fake | AWS | Esperado | Estado | Nota |\n|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		exp := r.Expected
		if r.Unsure && exp != "" {
			exp += " (no verificado)"
		}
		fmt.Fprintf(&md, "| %s | %s | %s | %s | %s | %s | %s | %s |\n", esc(r.Scenario), esc(r.Assumption), esc(r.Key), esc(r.Fake), esc(r.AWS), esc(exp), r.Status, esc(r.Note))
	}
	md.WriteString(revisionMatrix())
	return os.WriteFile(filepath.Join(dir, "parity-report.md"), []byte(md.String()), 0o644)
}

func verdict(v string) string {
	switch v {
	case "changed":
		return "cambia"
	case "same":
		return "no cambia"
	case "-", "":
		return "-"
	}
	return v
}

// revisionMatrix renders the operation x resource table of the scenario
// revision_id_changing_operations. It must be called with repMu held.
func revisionMatrix() string {
	const scenario = "revision_id_changing_operations"
	type cell struct{ fake, aws string }
	cells := map[string]map[string]cell{}
	order := []string{}
	for _, r := range rows {
		if r.Scenario != scenario {
			continue
		}
		i := strings.LastIndex(r.Key, ".")
		if i < 0 || r.Key[i+1:] == "err" || r.Key[i+1:] == "http" {
			continue
		}
		op, res := r.Key[:i], r.Key[i+1:]
		if cells[op] == nil {
			cells[op] = map[string]cell{}
			order = append(order, op)
		}
		cells[op][res] = cell{r.Fake, r.AWS}
	}
	if len(order) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n## Operacion x recurso: que cambia el RevisionId (supuesto que sostiene: %s)\n\n", driftAssumption)
	b.WriteString("Cada celda es `fake / AWS`. Recursos: $LATEST = GetFunction sin qualifier; version = GetFunction con la version publicada; alias (fn) = GetFunction con Qualifier=alias; GetAlias = RevisionId del alias.\n\n")
	b.WriteString("| Operacion | $LATEST | version publicada | alias (GetFunction) | GetAlias |\n|---|---|---|---|---|\n")
	for _, op := range order {
		fmt.Fprintf(&b, "| %s", esc(op))
		for _, res := range revisionResources {
			c := cells[op][res]
			fmt.Fprintf(&b, " | %s / %s", verdict(c.fake), verdict(c.aws))
		}
		b.WriteString(" |\n")
	}
	return b.String()
}
