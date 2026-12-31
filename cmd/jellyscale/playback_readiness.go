package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"jellyscale/internal/config"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
)

type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }

func (f *stringListFlag) Set(value string) error {
	*f = append(*f, value)
	return nil
}

type readinessCLIConfig struct {
	configPath  string
	profiles    []string
	deviceFiles []string
	location    string
	scope       string
	severity    string
	categories  []string
	format      string
	limit       int
	failOn      string
}

func parseReadinessFlags(args []string) (readinessCLIConfig, error) {
	flags := flag.NewFlagSet("playback readiness", flag.ContinueOnError)
	flags.SetOutput(io.Discard)

	var out readinessCLIConfig
	profileList := flags.String("profile", strings.Join(playback.BuiltinReadinessProfileNames, ","), "")
	var deviceFiles stringListFlag
	flags.Var(&deviceFiles, "device", "")
	var categoryFlags stringListFlag
	flags.Var(&categoryFlags, "category", "")
	configPath := flags.String("config", "", "")
	location := flags.String("location", "", "")
	scope := flags.String("scope", playback.ReadinessScopeAll, "")
	severity := flags.String("severity", "", "")
	format := flags.String("format", "", "")
	jsonAlias := flags.Bool("json", false, "")
	limit := flags.Int("limit", 25, "")
	failOn := flags.String("fail-on", "none", "")

	if err := flags.Parse(args); err != nil {
		return out, fmt.Errorf("invalid flags: %w", err)
	}
	if flags.NArg() > 0 {
		return out, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *configPath == "" {
		return out, fmt.Errorf("name the configuration file with --config")
	}

	resolvedFormat := strings.ToLower(strings.TrimSpace(*format))
	switch {
	case *jsonAlias && resolvedFormat == "text":
		return out, fmt.Errorf("cannot combine --json with --format text")
	case *jsonAlias:
		resolvedFormat = "json"
	case resolvedFormat == "":
		resolvedFormat = "text"
	}
	if resolvedFormat != "text" && resolvedFormat != "json" {
		return out, fmt.Errorf("invalid --format %q (use text or json)", resolvedFormat)
	}

	resolvedScope := strings.ToLower(strings.TrimSpace(*scope))
	if !slices.Contains([]string{playback.ReadinessScopeAll, playback.ReadinessScopeLibrary, playback.ReadinessScopeCluster}, resolvedScope) {
		return out, fmt.Errorf("invalid --scope %q (use all, library, or cluster)", resolvedScope)
	}

	resolvedSeverity := strings.ToLower(strings.TrimSpace(*severity))
	if resolvedSeverity != "" && !slices.Contains([]string{playback.ReadinessSeverityError, playback.ReadinessSeverityWarn, playback.ReadinessSeverityInfo}, resolvedSeverity) {
		return out, fmt.Errorf("invalid --severity %q (use error, warn, or info)", resolvedSeverity)
	}

	resolvedFailOn := strings.ToLower(strings.TrimSpace(*failOn))
	if !slices.Contains([]string{"none", playback.ReadinessSeverityError, playback.ReadinessSeverityWarn}, resolvedFailOn) {
		return out, fmt.Errorf("invalid --fail-on %q (use none, error, or warn)", resolvedFailOn)
	}

	if *limit < 0 {
		return out, fmt.Errorf("invalid --limit %d (must be 0 or greater)", *limit)
	}

	out = readinessCLIConfig{
		configPath:  *configPath,
		profiles:    splitCSV(*profileList),
		deviceFiles: deviceFiles,
		location:    strings.TrimSpace(*location),
		scope:       resolvedScope,
		severity:    resolvedSeverity,
		format:      resolvedFormat,
		limit:       *limit,
		failOn:      resolvedFailOn,
	}
	for _, raw := range categoryFlags {
		for _, cat := range splitCSV(raw) {
			lc := strings.ToLower(cat)
			if !playback.IsKnownReadinessCategory(lc) {
				return out, fmt.Errorf("unknown --category %q (valid: %s)", cat, strings.Join(playback.KnownReadinessCategories(), ", "))
			}
			out.categories = append(out.categories, lc)
		}
	}
	return out, nil
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func loadCustomReadinessDevices(paths []string, reserved map[string]bool) ([]playback.ReadinessProfile, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	used := make(map[string]bool, len(reserved)+len(paths))
	for k, v := range reserved {
		used[k] = v
	}
	out := make([]playback.ReadinessProfile, 0, len(paths))
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, fmt.Errorf("the --device file %q can't be read", people.Printable(p))
		}
		device, err := readDevice(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("the --device file %q %v", people.Printable(p), err)
		}
		base := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		base = strings.TrimSpace(people.Printable(base))
		if base == "" {
			base = "custom-device"
		}
		name := base
		for n := 2; used[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		used[strings.ToLower(name)] = true
		out = append(out, playback.ReadinessProfile{Name: name, Device: device, Custom: true})
	}
	return out, nil
}

// runPlaybackReadiness audits inspected library files and idle-cluster capacity
// across built-in and custom device profiles without transcoding, media-store
// I/O, or database schema changes.
func runPlaybackReadiness(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	opts, err := parseReadinessFlags(args)
	if err != nil {
		fmt.Printf("Not done: %s.\n", err)
		os.Exit(1)
	}
	reserved := make(map[string]bool, len(opts.profiles))
	for _, name := range opts.profiles {
		reserved[strings.ToLower(name)] = true
	}
	custom, err := loadCustomReadinessDevices(opts.deviceFiles, reserved)
	if err != nil {
		fmt.Printf("Not done: %s.\n", err)
		os.Exit(1)
	}
	profiles, err := playback.ResolveReadinessProfiles(opts.profiles, custom)
	if err != nil {
		fmt.Printf("Not done: %s.\n", err)
		os.Exit(1)
	}

	cfg, err := config.Read(opts.configPath)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	pool, err := openOperatorPool(opts.configPath)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer pool.Close()

	report, err := playback.Readiness(context.Background(), pool, playback.ReadinessOptions{
		Profiles:    profiles,
		Location:    opts.location,
		Scope:       opts.scope,
		MinSeverity: opts.severity,
		Categories:  opts.categories,
		Prepare:     cfg.Prepared(),
		PrepareHDR:  cfg.PreparedHDR(),
	})
	if err != nil {
		notDone(err)
	}

	if err := writeReadinessReport(os.Stdout, report, opts.format, opts.limit); err != nil {
		notDone(err)
	}
	if code := report.FailCode(opts.failOn); code != 0 {
		os.Exit(code)
	}
}

type readinessJSONOutput struct {
	playback.ReadinessReport
	OmittedFindings int `json:"omittedFindings,omitempty"`
}

func writeReadinessReport(out io.Writer, report playback.ReadinessReport, format string, limit int) error {
	if format == "json" {
		payload := readinessJSONOutput{ReadinessReport: report}
		if limit > 0 && len(payload.Findings) > limit {
			payload.OmittedFindings = len(payload.Findings) - limit
			payload.Findings = payload.Findings[:limit]
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	}
	return writeReadinessText(out, report, limit)
}

func writeReadinessText(out io.Writer, report playback.ReadinessReport, limit int) error {
	tr := report.Transient
	fmt.Fprintf(out, "Playback Readiness Report (%s)\n", report.GeneratedAt.UTC().Format("2006-01-02T15:04:05Z"))
	scopeLine := fmt.Sprintf("Scope: %s", report.Scope)
	if report.Location != "" {
		scopeLine += fmt.Sprintf("  Location: %s", people.Printable(report.Location))
	}
	fmt.Fprintf(out, "%s  Scanned: %d items, %d versions, %d copies\n\n",
		scopeLine, report.ItemsScanned, report.VersionsEvaluated, report.CopiesEvaluated)

	fmt.Fprintln(out, "1. Transient Cluster & Background Snapshot (excluded from --fail-on)")
	fmt.Fprintf(out, "   Workers (v%d): %d live (%d GPU, %d hw-encode, %d busy, %d joining, %d unconfirmed rehearsal)\n",
		tr.OutputVersion, tr.LiveWorkers, tr.GPUWorkers, tr.HardwareEncodeWorkers,
		tr.BusyWorkers, tr.JoiningWorkers, tr.UnconfirmedRehearsalWorkers)
	if tr.OtherVersionWorkers > 0 {
		fmt.Fprintf(out, "   Other worker versions: %d (versions: %v)\n", tr.OtherVersionWorkers, tr.WorkerVersions)
	}
	fmt.Fprintf(out, "   Live jobs: %d viewer running, %d viewer queued, %d helper running, %d prepare running, %d slow cooldown(s)\n",
		tr.RunningViewerJobs, tr.QueuedViewerJobs, tr.RunningHelperJobs, tr.RunningPrepareJobs, tr.SlowCooldownSpecs)
	fmt.Fprintf(out, "   Backfills: %d pending DV P7 reading(s), %d pending subtitle copy(ies), %d subtitle job(s) queued/%d running/%d failed (%d permanent)\n",
		tr.PendingDVBackfillReadings, tr.PendingSubtitleBackfillCopies,
		tr.SubtitleJobsQueued, tr.SubtitleJobsRunning, tr.SubtitleJobsFailed, tr.SubtitleJobsFailedPermanent)
	if tr.LatestScanID > 0 {
		scanLine := fmt.Sprintf("   Latest scan #%d (%s): %d note(s)", tr.LatestScanID, people.Printable(tr.LatestScanState), tr.LatestScanNotesCount)
		if tr.LatestScanNotesCount > 0 {
			scanLine += " (see: jellyscale scan report --config FILE)"
		}
		fmt.Fprintln(out, scanLine)
	}
	fmt.Fprintln(out)

	var totalLibrary, totalCluster int
	for _, f := range report.Findings {
		if f.Scope == playback.ReadinessScopeCluster {
			totalCluster++
		} else {
			totalLibrary++
		}
	}

	shown := report.Findings
	omitted := 0
	if limit > 0 && len(report.Findings) > limit {
		shown = report.Findings[:limit]
		omitted = len(report.Findings) - limit
	}

	var libraryFindings, clusterFindings []playback.ReadinessFinding
	for _, f := range shown {
		if f.Scope == playback.ReadinessScopeCluster {
			clusterFindings = append(clusterFindings, f)
		} else {
			libraryFindings = append(libraryFindings, f)
		}
	}

	fmt.Fprintf(out, "2. Intrinsic File / Container / Track Issues (%d)\n", totalLibrary)
	if len(libraryFindings) == 0 {
		if totalLibrary > 0 {
			fmt.Fprintln(out, "   Omitted by --limit in favor of higher-severity findings.")
		} else {
			fmt.Fprintln(out, "   None.")
		}
	} else {
		for _, f := range libraryFindings {
			writeFindingLine(out, f)
		}
	}
	fmt.Fprintln(out)

	fmt.Fprintln(out, "3. Profile Compatibility Matrix & Structural Cluster Limits")
	fmt.Fprintln(out, "   Profile            Direct  Remux  AudioConv  Prepared  LiveGPU  LiveCPU  Blocked  Unplayable")
	for _, p := range report.Profiles {
		fmt.Fprintf(out, "   %-18s %6d %6d %10d %9d %8d %8d %8d %11d\n",
			people.Printable(p.Profile), p.DirectPlay, p.Remux, p.AudioConvert,
			p.PreparedReady, p.LiveReencodeGPU, p.LiveReencodeCPU, p.LiveReencodeBlocked, p.Unplayable)
	}
	fmt.Fprintf(out, "   Structural cluster findings (%d):\n", totalCluster)
	if len(clusterFindings) == 0 {
		if totalCluster > 0 {
			fmt.Fprintln(out, "   Omitted by --limit in favor of higher-severity findings.")
		} else {
			fmt.Fprintln(out, "   None.")
		}
	} else {
		for _, f := range clusterFindings {
			writeFindingLine(out, f)
		}
	}
	fmt.Fprintln(out)

	if omitted > 0 {
		fmt.Fprintf(out, "Showing %d of %d findings (--limit %d; pass --limit 0 to show all).\n",
			report.Summary.Total-omitted, report.Summary.Total, limit)
	}
	fmt.Fprintf(out, "Summary: %d error(s), %d warning(s), %d info (%d total).\n",
		report.Summary.Errors, report.Summary.Warnings, report.Summary.Info, report.Summary.Total)
	return nil
}

func writeFindingLine(out io.Writer, f playback.ReadinessFinding) {
	subject := ""
	if f.Title != "" {
		subject = people.Printable(f.Title)
		if f.Year != nil {
			subject += fmt.Sprintf(" (%d)", *f.Year)
		}
	}
	if len(f.Profiles) > 0 {
		if subject != "" {
			subject += " "
		}
		subject += "[" + people.Printable(strings.Join(f.Profiles, ",")) + "]"
	}
	if subject != "" {
		fmt.Fprintf(out, "   [%-5s] %-29s %s — %s\n",
			strings.ToUpper(f.Severity), f.Category, subject, people.Printable(f.Summary))
		return
	}
	fmt.Fprintf(out, "   [%-5s] %-29s %s\n",
		strings.ToUpper(f.Severity), f.Category, people.Printable(f.Summary))
}
