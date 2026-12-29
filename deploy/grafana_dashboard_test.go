package deploy_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// omittedDashboardMetrics lists exported jellyscale_* metrics that are
// intentionally left off deploy/grafana/jellyscale-dashboard.json, with a
// brief operator reason for each. Every entry must exist in the product and
// must not already appear in the dashboard.
var omittedDashboardMetrics = map[string]string{
	"jellyscale_text_derivation_film_bytes_total": "low-level PGS OCR byte volume; outcomes are shown via jellyscale_text_derivations_total",
	"jellyscale_playback_trace_records_total":     "internal failure-trace writer queue counter; operators inspect traces via logs and Postgres",
	"jellyscale_playback_trace_recoveries_total":  "internal failure-trace writer recovery counter paired with jellyscale_playback_trace_records_total",
	"jellyscale_remote_watch_state":               "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
	"jellyscale_remote_watch_directories":         "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
	"jellyscale_remote_watch_backlog_folders":     "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
	"jellyscale_remote_watch_hints_sent_total":    "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
	"jellyscale_remote_watch_hints_retried_total": "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
	"jellyscale_remote_watch_hints_dropped_total": "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
	"jellyscale_remote_watch_overflows_total":     "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
	"jellyscale_remote_watch_retries_total":       "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
	"jellyscale_remote_watch_requests_total":      "emitted by standalone jellyscale watch --metrics-listen, not the server pods",
}

// clusterWideGauges are reported identically by every replica (or every
// worker) from Postgres or shared config. Summing them directly across pods
// multiplies the figure by replica count; queries must deduplicate with max.
var clusterWideGauges = []string{
	"jellyscale_playbacks_active",
	"jellyscale_prepared_renditions",
	"jellyscale_transcode_queue_depth",
	"jellyscale_transcode_queue_cores",
	"jellyscale_transcode_store_bytes",
	"jellyscale_transcode_store_budget_bytes",
	"jellyscale_metadata_enrichment_state",
	"jellyscale_watch_missed_events_needs_scan",
	"jellyscale_watch_last_reconciliation_timestamp_seconds",
}

type dashboardJSON struct {
	UID           string `json:"uid"`
	Title         string `json:"title"`
	SchemaVersion int    `json:"schemaVersion"`
	Templating    struct {
		List []struct {
			Name  string `json:"name"`
			Type  string `json:"type"`
			Query any    `json:"query"`
		} `json:"list"`
	} `json:"templating"`
	Panels []dashboardPanel `json:"panels"`
}

type dashboardPanel struct {
	ID         int                  `json:"id"`
	Type       string               `json:"type"`
	Title      string               `json:"title"`
	Datasource *dashboardDatasource `json:"datasource"`
	GridPos    struct {
		X int `json:"x"`
		Y int `json:"y"`
		W int `json:"w"`
		H int `json:"h"`
	} `json:"gridPos"`
	Targets []struct {
		RefID      string               `json:"refId"`
		Datasource *dashboardDatasource `json:"datasource"`
		Expr       string               `json:"expr"`
	} `json:"targets"`
}

type dashboardDatasource struct {
	Type string `json:"type"`
	UID  string `json:"uid"`
}

var metricRefRe = regexp.MustCompile(`\bjellyscale_[a-z0-9_]+\b`)

// exportedMetrics extracts every jellyscale_* metric name and whether it is a
// histogram by parsing Go source files under cmd and internal.
func exportedMetrics(t *testing.T, repoRoot string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	found := map[string]bool{}

	for _, root := range []string{"cmd", "internal"} {
		dir := filepath.Join(repoRoot, root)
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok || pkg.Name != "prometheus" {
					return true
				}
				switch sel.Sel.Name {
				case "NewDesc":
					if len(call.Args) == 0 {
						return true
					}
					if name, ok := stringLiteral(call.Args[0]); ok && strings.HasPrefix(name, "jellyscale_") {
						found[name] = false
					}
				case "NewCounter", "NewCounterVec", "NewGauge", "NewGaugeVec", "NewHistogram", "NewHistogramVec", "NewSummary", "NewSummaryVec":
					if len(call.Args) == 0 {
						return true
					}
					isHistogram := sel.Sel.Name == "NewHistogram" || sel.Sel.Name == "NewHistogramVec"
					if name, ok := optsName(call.Args[0]); ok && strings.HasPrefix(name, "jellyscale_") {
						found[name] = found[name] || isHistogram
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(found) == 0 {
		t.Fatal("found no exported jellyscale_* metrics")
	}
	return found
}

func stringLiteral(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return val, true
}

func optsName(expr ast.Expr) (string, bool) {
	comp, ok := expr.(*ast.CompositeLit)
	if !ok {
		return "", false
	}
	for _, elt := range comp.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "Name" {
			continue
		}
		return stringLiteral(kv.Value)
	}
	return "", false
}

func resolveMetricName(ref string, exported map[string]bool) (string, bool) {
	if _, ok := exported[ref]; ok {
		return ref, true
	}
	for _, suffix := range []string{"_bucket", "_sum", "_count"} {
		if base, ok := strings.CutSuffix(ref, suffix); ok {
			if isHist, exists := exported[base]; exists && isHist {
				return base, true
			}
		}
	}
	return "", false
}

func checkBalancedPromQL(expr string) string {
	var stack []byte
	inStr := false
	escaped := false
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '(', '{', '[':
			stack = append(stack, c)
		case ')', '}', ']':
			want := map[byte]byte{')': '(', '}': '{', ']': '['}[c]
			if len(stack) == 0 || stack[len(stack)-1] != want {
				return "unmatched closing delimiter " + string(c)
			}
			stack = stack[:len(stack)-1]
		}
	}
	if inStr {
		return "unterminated string literal"
	}
	if len(stack) > 0 {
		return "unclosed delimiter " + string(stack[len(stack)-1])
	}
	return ""
}

func TestGrafanaDashboard(t *testing.T) {
	dashPath := filepath.Join("grafana", "jellyscale-dashboard.json")
	raw, err := os.ReadFile(dashPath)
	if err != nil {
		t.Fatalf("read %s: %v", dashPath, err)
	}

	var dash dashboardJSON
	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatalf("invalid dashboard JSON: %v", err)
	}
	if dash.UID == "" || dash.Title == "" || dash.SchemaVersion <= 0 {
		t.Fatalf("dashboard missing uid, title, or schemaVersion")
	}
	if len(dash.Panels) == 0 {
		t.Fatal("dashboard has no panels")
	}

	// Verify portable Prometheus datasource templating and no homelab-specific text.
	hasDatasourceVar := false
	for _, v := range dash.Templating.List {
		if v.Name == "datasource" && v.Type == "datasource" && v.Query == "prometheus" {
			hasDatasourceVar = true
		}
	}
	if !hasDatasourceVar {
		t.Error("dashboard must define a portable Prometheus datasource template variable named \"datasource\"")
	}
	lowerRaw := strings.ToLower(string(raw))
	for _, forbidden := range []string{
		"victorialogs",
		"victoriametrics",
		"cnpg",
		"cilium",
		"velero",
		"synology",
		"homelab",
		`namespace="media"`,
		`pod=~"jellyscale-worker`,
	} {
		if strings.Contains(lowerRaw, forbidden) {
			t.Errorf("dashboard contains environment-specific string %q", forbidden)
		}
	}

	// Verify panel layout, datasource refs, and PromQL expressions.
	seenIDs := map[int]bool{}
	referenced := map[string]bool{}
	exported := exportedMetrics(t, "..")
	var directSumPatterns []*regexp.Regexp
	for _, name := range clusterWideGauges {
		directSumPatterns = append(directSumPatterns, regexp.MustCompile(`sum\s*(?:by\s*\([^)]*\)\s*)?\(\s*`+regexp.QuoteMeta(name)+`\b`))
	}

	for _, p := range dash.Panels {
		if p.ID <= 0 {
			t.Errorf("panel %q has invalid id %d", p.Title, p.ID)
		}
		if seenIDs[p.ID] {
			t.Errorf("duplicate panel id %d (%q)", p.ID, p.Title)
		}
		seenIDs[p.ID] = true

		if p.GridPos.X < 0 || p.GridPos.Y < 0 || p.GridPos.W <= 0 || p.GridPos.H <= 0 || p.GridPos.X+p.GridPos.W > 24 {
			t.Errorf("panel %q has invalid gridPos %+v", p.Title, p.GridPos)
		}
		if p.Type == "row" {
			continue
		}
		if p.Datasource == nil || p.Datasource.Type != "prometheus" || p.Datasource.UID != "${datasource}" {
			t.Errorf("panel %q must use portable datasource {type: prometheus, uid: ${datasource}}, got %+v", p.Title, p.Datasource)
		}
		if len(p.Targets) == 0 {
			t.Errorf("panel %q has no targets", p.Title)
		}
		seenRefs := map[string]bool{}
		for _, target := range p.Targets {
			if target.RefID == "" || seenRefs[target.RefID] {
				t.Errorf("panel %q has missing or duplicate refId %q", p.Title, target.RefID)
			}
			seenRefs[target.RefID] = true
			if target.Datasource == nil || target.Datasource.Type != "prometheus" || target.Datasource.UID != "${datasource}" {
				t.Errorf("panel %q target %s must use portable datasource {type: prometheus, uid: ${datasource}}, got %+v", p.Title, target.RefID, target.Datasource)
			}
			expr := strings.TrimSpace(target.Expr)
			if expr == "" {
				t.Errorf("panel %q target %s has empty expr", p.Title, target.RefID)
				continue
			}
			if problem := checkBalancedPromQL(expr); problem != "" {
				t.Errorf("panel %q target %s has invalid PromQL (%s): %s", p.Title, target.RefID, problem, expr)
			}
			for _, re := range directSumPatterns {
				if re.MatchString(expr) {
					t.Errorf("panel %q target %s sums a cluster-wide gauge without deduplicating with max: %s", p.Title, target.RefID, expr)
				}
			}
			for _, ref := range metricRefRe.FindAllString(expr, -1) {
				base, ok := resolveMetricName(ref, exported)
				if !ok {
					t.Errorf("panel %q target %s references unknown metric %q", p.Title, target.RefID, ref)
					continue
				}
				referenced[base] = true
			}
		}
	}

	// Verify every exported metric is either graphed or explicitly omitted.
	for name := range exported {
		if referenced[name] {
			continue
		}
		reason, omitted := omittedDashboardMetrics[name]
		if !omitted {
			t.Errorf("exported metric %q is neither referenced in %s nor listed in omittedDashboardMetrics", name, dashPath)
		} else if strings.TrimSpace(reason) == "" {
			t.Errorf("omitted metric %q must include a reason", name)
		}
	}

	// Verify the omission list has no stale or redundant entries.
	for name := range omittedDashboardMetrics {
		if _, ok := exported[name]; !ok {
			t.Errorf("omittedDashboardMetrics lists unknown metric %q", name)
		}
		if referenced[name] {
			t.Errorf("omittedDashboardMetrics lists %q, which is already referenced in the dashboard", name)
		}
	}
}
