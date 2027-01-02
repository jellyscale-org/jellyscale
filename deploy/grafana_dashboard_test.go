package deploy_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	"jellyscale_subtitle_delivery_total":          "first-play subtitle readiness counter exported for Prometheus queries",
	"jellyscale_subtitle_wait_seconds":            "subtitle delivery wait latency histogram exported for Prometheus queries",
	"jellyscale_proactive_subtitle_jobs_total":    "proactive subtitle preparation outcome counter exported for Prometheus queries",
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

// targetLabels are added by Prometheus/Kubernetes scraping rather than
// declared on the exported Go metric itself.
var targetLabels = map[string]bool{
	"__name__":     true,
	"container":    true,
	"endpoint":     true,
	"exported_job": true,
	"instance":     true,
	"job":          true,
	"namespace":    true,
	"pod":          true,
	"prometheus":   true,
	"service":      true,
}

type metricInfo struct {
	histogram bool
	labels    map[string]bool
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
	Panels []dashboardPanel `json:"panels"`
}

type dashboardDatasource struct {
	Type string `json:"type"`
	UID  string `json:"uid"`
}

var (
	metricRefRe      = regexp.MustCompile(`\bjellyscale_[a-z0-9_]+\b`)
	aggModifierRe    = regexp.MustCompile(`\b(?:by|without)\s*\(([^)]*)\)`)
	labelMatcherRe   = regexp.MustCompile(`\{([^}]*)\}`)
	singleMatcherRe  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(?:=|!=|=~|!~)`)
	stringLiteralKey = regexp.MustCompile(`"([^"\\]|\\.)*"`)
)

// exportedMetrics parses Go source files under cmd and internal to collect
// every exported jellyscale_* metric, whether it is a histogram, and its
// declared label names.
func exportedMetrics(t *testing.T, repoRoot string) map[string]*metricInfo {
	t.Helper()
	fset := token.NewFileSet()
	found := map[string]*metricInfo{}

	for _, root := range []string{"cmd", "internal"} {
		dir := filepath.Join(repoRoot, root)
		filesByDir := map[string][]*ast.File{}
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
			pkgDir := filepath.Dir(path)
			filesByDir[pkgDir] = append(filesByDir[pkgDir], file)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}

		for _, files := range filesByDir {
			consts := collectPackageStringConsts(files)
			for _, file := range files {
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
					if !ok || (pkg.Name != "prometheus" && pkg.Name != "promauto") {
						return true
					}
					recordMetricCall(found, sel.Sel.Name, call.Args, consts)
					return true
				})
			}
		}
	}
	if len(found) == 0 {
		t.Fatal("found no exported jellyscale_* metrics")
	}
	return found
}

func collectPackageStringConsts(files []*ast.File) map[string]string {
	consts := map[string]string{}
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if val, ok := resolveStringExpr(vs.Values[i], consts); ok {
							consts[name.Name] = val
						}
					}
				}
			}
		}
	}
	return consts
}

func recordMetricCall(found map[string]*metricInfo, fn string, args []ast.Expr, consts map[string]string) {
	if len(args) == 0 {
		return
	}
	var name string
	var ok bool
	isHistogram := fn == "NewHistogram" || fn == "NewHistogramVec"
	labels := map[string]bool{}

	switch fn {
	case "NewDesc":
		name, ok = resolveStringExpr(args[0], consts)
		if len(args) >= 3 {
			for _, l := range stringSliceLiteral(args[2], consts) {
				labels[l] = true
			}
		}
		if len(args) >= 4 {
			for _, l := range mapKeysLiteral(args[3], consts) {
				labels[l] = true
			}
		}
	case "NewCounter", "NewCounterVec", "NewGauge", "NewGaugeVec",
		"NewHistogram", "NewHistogramVec", "NewSummary", "NewSummaryVec",
		"NewCounterFunc", "NewGaugeFunc", "NewUntypedFunc":
		name, ok = optsNameAndLabels(args[0], consts, labels)
		if strings.HasSuffix(fn, "Vec") && len(args) >= 2 {
			for _, l := range stringSliceLiteral(args[1], consts) {
				labels[l] = true
			}
		}
	default:
		return
	}

	if !ok || !strings.HasPrefix(name, "jellyscale_") {
		return
	}
	info, exists := found[name]
	if !exists {
		info = &metricInfo{labels: map[string]bool{}}
		found[name] = info
	}
	info.histogram = info.histogram || isHistogram
	for l := range labels {
		info.labels[l] = true
	}
}

func resolveStringExpr(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		val, err := strconv.Unquote(e.Value)
		return val, err == nil
	case *ast.Ident:
		val, ok := consts[e.Name]
		return val, ok
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		left, lok := resolveStringExpr(e.X, consts)
		right, rok := resolveStringExpr(e.Y, consts)
		if lok && rok {
			return left + right, true
		}
	case *ast.CallExpr:
		sel, ok := e.Fun.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "prometheus" || sel.Sel.Name != "BuildFQName" || len(e.Args) != 3 {
			return "", false
		}
		ns, ok1 := resolveStringExpr(e.Args[0], consts)
		sub, ok2 := resolveStringExpr(e.Args[1], consts)
		name, ok3 := resolveStringExpr(e.Args[2], consts)
		if !ok1 || !ok2 || !ok3 {
			return "", false
		}
		return buildFQName(ns, sub, name), true
	}
	return "", false
}

func buildFQName(ns, sub, name string) string {
	if name == "" {
		return ""
	}
	var parts []string
	for _, p := range []string{ns, sub, name} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "_")
}

func optsNameAndLabels(expr ast.Expr, consts map[string]string, labels map[string]bool) (string, bool) {
	comp, ok := expr.(*ast.CompositeLit)
	if !ok {
		return "", false
	}
	var ns, sub, name string
	for _, elt := range comp.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "Namespace":
			if v, ok := resolveStringExpr(kv.Value, consts); ok {
				ns = v
			}
		case "Subsystem":
			if v, ok := resolveStringExpr(kv.Value, consts); ok {
				sub = v
			}
		case "Name":
			if v, ok := resolveStringExpr(kv.Value, consts); ok {
				name = v
			}
		case "ConstLabels":
			for _, l := range mapKeysLiteral(kv.Value, consts) {
				labels[l] = true
			}
		}
	}
	fq := buildFQName(ns, sub, name)
	return fq, fq != ""
}

func stringSliceLiteral(expr ast.Expr, consts map[string]string) []string {
	comp, ok := expr.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var out []string
	for _, elt := range comp.Elts {
		if v, ok := resolveStringExpr(elt, consts); ok {
			out = append(out, v)
		}
	}
	return out
}

func mapKeysLiteral(expr ast.Expr, consts map[string]string) []string {
	comp, ok := expr.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var out []string
	for _, elt := range comp.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if v, ok := resolveStringExpr(kv.Key, consts); ok {
			out = append(out, v)
		}
	}
	return out
}

func resolveMetricName(ref string, exported map[string]*metricInfo) (string, bool) {
	if _, ok := exported[ref]; ok {
		return ref, true
	}
	for _, suffix := range []string{"_bucket", "_sum", "_count"} {
		if base, ok := strings.CutSuffix(ref, suffix); ok {
			if info, exists := exported[base]; exists && info.histogram {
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

func stripStringLiterals(expr string) string {
	return stringLiteralKey.ReplaceAllString(expr, `""`)
}

// checkDirectClusterSum flags any PromQL expression that sums a cluster-wide
// gauge without first deduplicating replicas with max.
func checkDirectClusterSum(expr string, metricName string) bool {
	// Prefix form: sum(...) (<metric>...) or sum by/without (...) (<metric>...)
	prefix := regexp.MustCompile(`\bsum\s*(?:(?:by|without)\s*\([^)]*\)\s*)?\(\s*` + regexp.QuoteMeta(metricName) + `\b`)
	if prefix.MatchString(expr) {
		return true
	}
	// Suffix form: sum(<metric>...) by/without (...)
	suffix := regexp.MustCompile(`\bsum\s*\(\s*` + regexp.QuoteMeta(metricName) + `\b[^)]*\)\s*(?:by|without)\s*\(`)
	return suffix.MatchString(expr)
}

// maxDroppingLabel is the label of a cluster-wide gauge that a max by over it
// leaves out, so that series which add up are collapsed to the largest.
func maxDroppingLabel(expr, metricName string, info *metricInfo) string {
	by := regexp.MustCompile(`\bmax\s+by\s*\(([^)]*)\)\s*\(\s*` + regexp.QuoteMeta(metricName) + `\b`)
	for _, m := range by.FindAllStringSubmatch(expr, -1) {
		kept := map[string]bool{}
		for _, part := range strings.Split(m[1], ",") {
			kept[strings.TrimSpace(part)] = true
		}
		for label := range info.labels {
			if !kept[label] {
				return label
			}
		}
	}
	return ""
}

// ignoresAppFilter reports a use of a metric that the app variable would not narrow.
func ignoresAppFilter(expr, ref string) bool {
	uses := regexp.MustCompile(`\b` + ref + `\b(?:\{[^}]*\})?`)
	for _, use := range uses.FindAllString(expr, -1) {
		if !strings.Contains(use, `app=~"$app"`) {
			return true
		}
	}
	return false
}

func collectAllPanels(panels []dashboardPanel) []dashboardPanel {
	var all []dashboardPanel
	for _, p := range panels {
		all = append(all, p)
		if len(p.Panels) > 0 {
			all = append(all, collectAllPanels(p.Panels)...)
		}
	}
	return all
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
	if strings.Contains(string(raw), `"__inputs"`) {
		t.Error("dashboard must not include an unused __inputs block when using ${datasource} templating")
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

	hasAppVar := false
	for _, v := range dash.Templating.List {
		if v.Name == "app" && v.Type == "query" {
			hasAppVar = true
		}
	}
	if !hasAppVar {
		t.Error("dashboard must let an operator filter by a template variable named \"app\"")
	}
	playbacksByApp := false

	seenIDs := map[int]bool{}
	referenced := map[string]bool{}
	exported := exportedMetrics(t, "..")

	for _, p := range collectAllPanels(dash.Panels) {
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
			for _, cw := range clusterWideGauges {
				if checkDirectClusterSum(expr, cw) {
					t.Errorf("panel %q target %s sums cluster-wide gauge %q without deduplicating with max: %s", p.Title, target.RefID, cw, expr)
				}
			}

			allowedLabels := map[string]bool{}
			hasHistogram := false
			for _, ref := range metricRefRe.FindAllString(expr, -1) {
				base, ok := resolveMetricName(ref, exported)
				if !ok {
					t.Errorf("panel %q target %s references unknown metric %q", p.Title, target.RefID, ref)
					continue
				}
				referenced[base] = true
				info := exported[base]
				if info.labels["app"] && ignoresAppFilter(expr, ref) {
					t.Errorf("panel %q target %s reads %q without the app filter: %s", p.Title, target.RefID, ref, expr)
				}
				if slices.Contains(clusterWideGauges, base) {
					if label := maxDroppingLabel(expr, ref, info); label != "" {
						t.Errorf("panel %q target %s takes max over %q across its %q series, which undercounts: %s", p.Title, target.RefID, ref, label, expr)
					}
				}
				if base == "jellyscale_playbacks_active" && strings.HasPrefix(expr, "sum by (app) ") {
					playbacksByApp = true
				}
				if info.histogram {
					hasHistogram = true
				}
				for l := range info.labels {
					allowedLabels[l] = true
				}
			}

			// Validate PromQL aggregation labels and matcher labels against declared + target labels.
			stripped := stripStringLiterals(expr)
			checkLabel := func(label, where string) {
				label = strings.TrimSpace(label)
				if label == "" {
					return
				}
				if label == "le" && hasHistogram {
					return
				}
				if targetLabels[label] || allowedLabels[label] {
					return
				}
				t.Errorf("panel %q target %s uses undeclared label %q in %s: %s", p.Title, target.RefID, label, where, expr)
			}
			for _, m := range aggModifierRe.FindAllStringSubmatch(stripped, -1) {
				for _, part := range strings.Split(m[1], ",") {
					checkLabel(part, "by/without")
				}
			}
			for _, m := range labelMatcherRe.FindAllStringSubmatch(stripped, -1) {
				for _, lm := range singleMatcherRe.FindAllStringSubmatch(m[1], -1) {
					checkLabel(lm[1], "matcher")
				}
			}
		}
	}

	if !playbacksByApp {
		t.Error("dashboard must show active playbacks by app")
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

// notEventCounts are the counters a panel may read as Prometheus gives them, each
// because what the panel shows is not a number of events.
var notEventCounts = map[string]string{
	"jellyscale_segment_wait_seconds_bucket":               "quantiles of a wait; the requests are counted in their own panel",
	"jellyscale_playback_report_film_ahead_seconds_bucket": "quantiles of how far ahead the film is",
	"jellyscale_playback_recovery_spent_seconds_bucket":    "quantiles of a budget; the incidents are counted in their own panel",
	"jellyscale_store_bytes_total":                         "throughput in bytes a second",
	"jellyscale_db_pool_acquire_wait_seconds_total":        "the average wait of an acquire, a ratio",
	"jellyscale_db_pool_acquires_total":                    "the divisor of that average",
}

// eventsCounted is the one way a panel counts a counter's events over window: the
// differences between one step and the next, added up. increase() and rate() leave
// out the first event of a series, which on a small server is most failures. What a
// step's value is compared with, in order:
//   - 0, where the target was just read without the series;
//   - the value last collected, unless a young process has not been read before;
//   - 0, for a young process, or a target read in the last five minutes;
//   - itself, which counts nothing: Prometheus does not know when it happened.
//
// A value below what it is compared with is a restarted count, all of it new.
func eventsCounted(counter, window string) string {
	return strings.NewReplacer(
		"C", counter,
		"W", window,
		"P", `jellyscale_db_pool_max_connections{namespace=~"$namespace"}`,
		"S", `process_start_time_seconds{namespace=~"$namespace"}`,
	).Replace("sum_over_time(((C - (" +
		"(0 * C unless C offset 15s) and on (instance, job) P offset 15s" +
		" or last_over_time(C[1d] offset 15s) unless on (instance, job) (S > time() - 300 unless abs(S - last_over_time(S[5m] offset 15s)) < 5)" +
		" or 0 * C and on (instance, job) (S > time() - 300 or last_over_time(P[5m] offset 15s))" +
		" or C) >= 0) or C * 1)[W:15s])")
}

// A panel that reads a counter any other way leaves out its first event.
func TestGrafanaDashboardCountsFirstEvents(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("grafana", "jellyscale-dashboard.json"))
	if err != nil {
		t.Fatal(err)
	}
	var dash dashboardJSON
	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatal(err)
	}
	counterRe := regexp.MustCompile(`\bjellyscale_[a-z0-9_]+_(?:total|count|sum|bucket)\b(?:\{[^}]*\})?`)
	counted := 0
	for _, p := range collectAllPanels(dash.Panels) {
		for _, target := range p.Targets {
			rest := target.Expr
			for _, counter := range counterRe.FindAllString(target.Expr, -1) {
				for _, window := range []string{"24h", "$__rate_interval"} {
					want := eventsCounted(counter, window)
					counted += strings.Count(rest, want)
					rest = strings.ReplaceAll(rest, want, "")
				}
			}
			for _, left := range counterRe.FindAllString(rest, -1) {
				name, _, _ := strings.Cut(left, "{")
				if notEventCounts[name] == "" {
					t.Errorf("panel %q target %s leaves out the first event of %s: count it as eventsCounted does", p.Title, target.RefID, name)
					break
				}
			}
		}
	}
	if counted == 0 {
		t.Error("no panel counts events")
	}
}
