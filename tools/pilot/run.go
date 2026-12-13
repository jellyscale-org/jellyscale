// The run command: one deployment, five gates, one results folder. It
// signs in once per credential it needs (a TV device the operator approves;
// the credential lives only in its token file, outside the repository),
// plays in the reference player, and writes results.json and summary.md to
// --out. Gate verdicts are measurements read against thresholds and
// published with their failed share; the run itself succeeds when it
// measured and wrote them down.
package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// runOptions is what one run was asked for. Title names default to the
// fixture matrix's own; a deployment with other films names its own.
type runOptions struct {
	Target        string
	TokenFile     string
	TokenFileB    string
	OtherToken    string
	ApproverFile  string
	OtherApprover string
	Out           string
	Starts        int
	ResumeTrials  int
	Gates         []string
	Direct        string
	Conversion    string
	ColdPrefix    string
	ColdTitles    []string
	ResumeTitle   string
	PrivacyTitle  string
	RecoveryTitle string
	SustainTitles []string
	FilmsDir      string
	Logs          []string
	Timeout       time.Duration
	SignInWait    time.Duration
	BrowserDir    string
	HLSPath       string
	RevokeCommand string
	AllowNotRun   bool
	// Saturation asks the saturation probe, which loads the deployment.
	Saturation       bool
	SaturationTitles []string
	SaturationHold   time.Duration

	RecoveryTrials  int
	RecoveryWait    time.Duration
	Duration        time.Duration
	StepWait        time.Duration
	MaxStreams      int
	Workers         int
	WorkerCPU       string // Normalized by validate: cores to two places, "uncapped" or "undeclared".
	ClientCPU       string // The same, for the reference player.
	KillMode        string // devserver or command.
	KillCommand     string
	RecoveryStart   time.Duration
	RecoverySpacing time.Duration
	Frontier        time.Duration
	FrontierWait    time.Duration
	BaselineResults string
	SubtitleCue     string
	ExtraTokenFiles []string
	Rig             bool // The log shows a devserver started with -rig-slow-worker.
	// NotRig is evidence of the opposite: the log holds devserver worker pid
	// lines and none carries the rig's marker. A deployment's own log holds
	// neither, so neither is known there.
	NotRig bool
}

func (set *runOptions) defaults() {
	if set.Direct == "" {
		set.Direct = "Aldervane"
	}
	if set.Conversion == "" {
		set.Conversion = "Brellowick"
	}
	if set.ResumeTitle == "" {
		set.ResumeTitle = set.Direct
	}
	if set.PrivacyTitle == "" {
		set.PrivacyTitle = set.Direct
	}
	if set.RecoveryTitle == "" {
		set.RecoveryTitle = "Estravell"
	}
	if set.RecoveryTrials == 0 {
		set.RecoveryTrials = 10
	}
	if set.Duration == 0 {
		set.Duration = 20 * time.Minute
	}
	if set.StepWait == 0 {
		set.StepWait = 15 * time.Second
	}
	if set.RecoveryWait == 0 {
		set.RecoveryWait = 20 * time.Second
	}
	if set.RecoveryStart == 0 {
		set.RecoveryStart = 30 * time.Second
	}
	if set.RecoverySpacing == 0 {
		set.RecoverySpacing = 2 * time.Minute
	}
	if set.Frontier == 0 {
		set.Frontier = 4 * time.Second
	}
	if set.FrontierWait == 0 {
		set.FrontierWait = 20 * time.Second
	}
	if set.MaxStreams == 0 {
		set.MaxStreams = 8
	}
	if set.SaturationHold == 0 {
		set.SaturationHold = time.Minute
	}
	if len(set.Gates) == 0 {
		set.Gates = []string{"g1", "g4", "g5"}
	}
	if set.HLSPath == "" {
		set.HLSPath = filepath.Join(set.BrowserDir, "node_modules", "hls.js", "dist", "hls.min.js")
	}
}

func (set runOptions) wants(gate string) bool {
	for _, each := range set.Gates {
		if each == gate {
			return true
		}
	}
	return false
}

// normalizeCores is a declared CPU cap as results publish it: a positive
// number of cores to two places, "uncapped", or "undeclared" when nothing
// was said. Anything else is refused, so free text never reaches a result.
func normalizeCores(text string) (string, error) {
	switch trimmed := strings.TrimSpace(text); trimmed {
	case "", "undeclared":
		return "undeclared", nil
	case "uncapped":
		return "uncapped", nil
	default:
		cores, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || !(cores > 0) || math.IsInf(cores, 0) {
			return "", fmt.Errorf("%q is not a number of cores: give one such as 1, 2.72 or uncapped", text)
		}
		return strconv.FormatFloat(cores, 'f', 2, 64), nil
	}
}

// capCores is a normalized cap's cores, and whether it is one.
func capCores(normalized string) (float64, bool) {
	cores, err := strconv.ParseFloat(normalized, 64)
	return cores, err == nil && cores > 0
}

// networkClass is the target as a result may publish it: the kind of
// network it was reached over, never its address.
func networkClass(target string) string {
	parsed, err := url.Parse(target)
	if err != nil || parsed.Hostname() == "" {
		return "unknown"
	}
	host := parsed.Hostname()
	if host == "localhost" {
		return "loopback"
	}
	address := net.ParseIP(host)
	switch {
	case address == nil:
		return "named-host"
	case address.IsLoopback():
		return "loopback"
	case address.IsPrivate() || address.IsLinkLocalUnicast():
		return "private-address"
	default:
		return "public-address"
	}
}

func (set runOptions) validate() error {
	if set.Target == "" {
		return fmt.Errorf("give --target URL, the deployment to measure")
	}
	if set.TokenFile == "" {
		return fmt.Errorf("give --token-file FILE, outside the repository, for the TV credential")
	}
	if repoPath(set.TokenFile) {
		return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", set.TokenFile)
	}
	if set.Out == "" {
		return fmt.Errorf("give --out DIR for results.json and summary.md")
	}
	if set.Starts < 1 {
		return fmt.Errorf("--starts is %d, want at least 1", set.Starts)
	}
	if set.ResumeTrials < 1 {
		return fmt.Errorf("--resume-trials is %d, want at least 1", set.ResumeTrials)
	}
	if set.Timeout <= 0 {
		return fmt.Errorf("--timeout is %v, want a positive bound for one start", set.Timeout)
	}
	for _, extra := range []string{set.TokenFileB, set.OtherToken, set.ApproverFile, set.OtherApprover} {
		if extra != "" && repoPath(extra) {
			return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", extra)
		}
	}
	for _, extra := range set.ExtraTokenFiles {
		if repoPath(extra) {
			return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", extra)
		}
	}
	for _, gate := range set.Gates {
		switch gate {
		case "g1", "g2", "g3", "g4", "g5":
		default:
			return fmt.Errorf("unknown gate %q: give g1, g2, g3, g4, g5", gate)
		}
	}
	labeledLogs := map[string]bool{}
	for _, spec := range set.Logs {
		label, path := logFileOf(spec)
		if path == "" {
			return fmt.Errorf("--log %q names worker %q but no file", spec, label)
		}
		if label != "" && labeledLogs[label] {
			return fmt.Errorf("--log names worker %q twice: give each worker's log file once", label)
		}
		labeledLogs[label] = true
	}
	if (set.Saturation || len(set.SaturationTitles) > 0) && !set.wants("g5") {
		return fmt.Errorf("--saturation and --saturation-titles belong to G5: add g5 to --gates")
	}
	if len(set.SaturationTitles) > perDevice {
		return fmt.Errorf("--saturation-titles names %d films; the probe plays at most %d, one device's playbacks", len(set.SaturationTitles), perDevice)
	}
	if set.wants("g5") && set.Saturation {
		if len(set.Logs) == 0 {
			return fmt.Errorf("the saturation probe needs the server log with --log: its budget, refusal and job records are the evidence")
		}
		if set.SaturationHold <= 0 || set.StepWait <= 0 {
			return fmt.Errorf("--saturation-hold and --step-wait must be positive")
		}
	}
	if set.wants("g2") {
		if set.Workers < 1 {
			return fmt.Errorf("the sustain gate needs the deployment's worker count: give --workers 1 or 2")
		}
		if set.Duration <= 0 {
			return fmt.Errorf("--duration is %v, want a positive hold for the sustaining step", set.Duration)
		}
		if set.MaxStreams < 1 {
			return fmt.Errorf("--max-streams is %d, want at least 1", set.MaxStreams)
		}
		if set.StepWait <= 0 {
			return fmt.Errorf("--step-wait is %v, want a positive observation for each step", set.StepWait)
		}
		if len(set.Logs) == 0 {
			return fmt.Errorf("the sustain gate needs the server log with --log: its job records prove each stream was a cold re-encode")
		}
		if set.FilmsDir == "" {
			return fmt.Errorf("the sustain gate needs --films-dir: two runs compare only when their films are the same files, by content")
		}
	}
	if set.wants("g3") {
		if set.RecoveryTrials < 1 {
			return fmt.Errorf("--recovery-trials is %d, want at least 1", set.RecoveryTrials)
		}
		if set.RecoveryWait <= 0 {
			return fmt.Errorf("--recovery-wait is %v, want a positive observation after the kill", set.RecoveryWait)
		}
		if len(set.Logs) == 0 {
			return fmt.Errorf("the recovery gate needs the server log with --log: the job-claim record in it names the worker to kill")
		}
		switch set.KillMode {
		case "devserver":
			if set.KillCommand != "" {
				return fmt.Errorf("--kill-mode devserver kills by pid; drop --kill-command, or give --kill-mode command")
			}
			if networkClass(set.Target) != "loopback" {
				return fmt.Errorf("--kill-mode devserver kills processes on this host, but the target is not on loopback")
			}
		case "command":
			if set.KillCommand == "" {
				return fmt.Errorf("--kill-mode command needs --kill-command CMD, the operator's way of killing a worker")
			}
		default:
			return fmt.Errorf("the recovery gate kills a worker: give --kill-mode devserver (a devserver on this host, by pid) or --kill-mode command with --kill-command")
		}
	}
	return nil
}

// repoPath says whether path resolves inside the working checkout. Token
// files there would be one careless commit from published.
func repoPath(path string) bool {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	work, err := os.Getwd()
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(work, absolute)
	if err != nil {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, "../")
}

type stringList []string

func (list *stringList) String() string { return strings.Join(*list, ",") }

func (list *stringList) Set(value string) error {
	*list = append(*list, value)
	return nil
}

// runGates measures the asked gates against the target and writes the
// results. A gate that cannot be asked at all — a title the deployment does
// not have, a browser that cannot start — stops the run before anything is
// measured, and says so.
func runGates(ctx context.Context, set runOptions) error {
	set.defaults()
	if err := set.validate(); err != nil {
		return err
	}
	var err error
	if set.WorkerCPU, err = normalizeCores(set.WorkerCPU); err != nil {
		return fmt.Errorf("--worker-cpu: %w", err)
	}
	if set.ClientCPU, err = normalizeCores(set.ClientCPU); err != nil {
		return fmt.Errorf("--client-cpu: %w", err)
	}
	api := newClient(set.Target)
	vocabulary, err := readRefusals(ctx, set.Target)
	if err != nil {
		return err
	}
	refusalVocabulary = vocabulary
	ref := &player{
		Target: set.Target, BrowserDir: set.BrowserDir, HLSPath: set.HLSPath, Timeout: set.Timeout,
	}
	if set.wants("g1") || set.wants("g2") || set.wants("g3") || set.wants("g4") || (set.wants("g5") && set.Saturation) {
		if err := ref.CheckBrowserTools(ctx); err != nil {
			return err
		}
	}

	signInCtx, cancelSignIns := context.WithTimeout(ctx, set.SignInWait)
	var token string
	token, err = api.EnsureToken(signInCtx, set.TokenFile, set.ApproverFile, "Pilot A")
	cancelSignIns()
	if err != nil {
		return fmt.Errorf("signing in: %w", err)
	}
	credentials := []string{token}

	var tokenB string
	if set.wants("g4") {
		if set.TokenFileB == "" {
			return fmt.Errorf("the resume gate needs a second device: give --token-file-b FILE")
		}
		signInCtx, cancelB := context.WithTimeout(ctx, set.SignInWait)
		tokenB, err = api.EnsureToken(signInCtx, set.TokenFileB, set.ApproverFile, "Pilot B")
		cancelB()
		if err != nil {
			return fmt.Errorf("signing in the second device: %w", err)
		}
		credentials = append(credentials, tokenB)
	}
	// Each stream a sustain run holds is its own device's playback (the
	// ninth on one device ends its oldest), so the run takes one credential
	// per eight streams from --extra-token-files, round-robin.
	sustainTokens := []string{token}
	if set.wants("g2") {
		for index, path := range set.ExtraTokenFiles {
			signInCtx, cancelExtra := context.WithTimeout(ctx, set.SignInWait)
			extra, err := api.EnsureToken(signInCtx, path, set.ApproverFile, fmt.Sprintf("Pilot S%d", index+1))
			cancelExtra()
			if err != nil {
				return fmt.Errorf("signing in sustain device %d: %w", index+1, err)
			}
			sustainTokens = append(sustainTokens, extra)
			credentials = append(credentials, extra)
		}
	}
	var otherToken string
	if set.wants("g5") && set.OtherToken != "" {
		signInCtx, cancelOther := context.WithTimeout(ctx, set.SignInWait)
		otherToken, err = api.EnsureToken(signInCtx, set.OtherToken, set.OtherApprover, "Pilot Other")
		cancelOther()
		if err != nil {
			return fmt.Errorf("signing in the second person: %w", err)
		}
		credentials = append(credentials, otherToken)
	}
	if set.ApproverFile != "" {
		if approver, err := loadToken(set.ApproverFile); err == nil {
			credentials = append(credentials, approver)
		}
	}
	if set.OtherApprover != "" {
		if approver, err := loadToken(set.OtherApprover); err == nil {
			credentials = append(credentials, approver)
		}
	}

	var before map[string]fileState
	if set.FilmsDir != "" {
		before, err = snapshotOriginals(set.FilmsDir)
		if err != nil {
			return fmt.Errorf("reading the originals before the run: %w", err)
		}
	}

	films, err := api.Films(ctx, token)
	if err != nil {
		return err
	}
	titleIDs := map[string]string{}
	var titleNames []string
	for _, film := range films {
		titleIDs[film.Name] = film.ID
		titleNames = append(titleNames, film.Name)
	}
	sort.Strings(titleNames)

	rep := report{
		Target: networkClass(set.Target), StartedAt: time.Now().Format(time.RFC3339), Evidence: evidenceLabel,
	}
	logText, err := readLogs(set.Logs)
	if err != nil {
		return fmt.Errorf("reading --log: %w", err)
	}
	set.Rig, set.NotRig = rigEvidence(logText)
	if set.Rig {
		rep.Rig = rigLabel
		fmt.Println("The log shows the slow-worker rig: every result is labelled " + rigLabel + ".")
	}
	var scanErrs []string

	if set.wants("g1") {
		if err := requireTitles(titleIDs, []string{set.Direct, set.Conversion}, titleNames); err != nil {
			return err
		}
		coldTitles, err := resolveColdTitles(titleIDs, titleNames, set)
		if err != nil {
			return err
		}
		set.ColdTitles = coldTitles
		rows, tails, err := runStartupGate(ctx, api, ref, set, token, titleIDs)
		scanErrs = append(scanErrs, tails...)
		if err != nil {
			return err
		}
		rep.Gates = append(rep.Gates, rows...)
	}

	if set.wants("g2") {
		sustainNames := set.SustainTitles
		if len(sustainNames) == 0 {
			// By default the unwatched copies: each stream's conversion
			// is its own job, as a sustained run must measure.
			prefix := set.ColdPrefix
			if prefix == "" {
				prefix = "Caldrevane Cold"
			}
			for _, name := range titleNames {
				if strings.HasPrefix(name, prefix) {
					sustainNames = append(sustainNames, name)
				}
			}
		}
		if len(sustainNames) == 0 {
			return fmt.Errorf("the sustain gate needs films of its own to convert: give --sustain-titles A,B,… or a --cold-prefix the copies share; the deployment has %s", strings.Join(titleNames, ", "))
		}
		if err := requireTitles(titleIDs, sustainNames, titleNames); err != nil {
			return err
		}
		if len(sustainNames) < set.MaxStreams {
			return fmt.Errorf("the sustain gate plays each stream from its own cold copy: --max-streams %d needs as many films, and %d are named", set.MaxStreams, len(sustainNames))
		}
		set.SustainTitles = sustainNames
		basis := sustainBasis{
			Settings: settingsOf(set, time.Duration(startTimeoutMs(set.Timeout))*time.Millisecond),
			Network:  networkClass(set.Target), Host: hostClass(networkClass(set.Target)),
			WorkerCPU: set.WorkerCPU, ClientCPU: set.ClientCPU,
		}
		baseline, hasBaseline, err := loadBaseline(set.BaselineResults)
		if err != nil {
			return err
		}
		if hasBaseline {
			if err := checkBaseline(baseline, set.Workers, basis); err != nil {
				return err
			}
		}
		row, tails, err := runSustainGate(ctx, ref, set, sustainTokens, titleIDs, basis, baseline, hasBaseline)
		scanErrs = append(scanErrs, tails...)
		if err != nil {
			return err
		}
		rep.Gates = append(rep.Gates, row)
	}

	if set.wants("g3") {
		if err := requireTitles(titleIDs, []string{set.RecoveryTitle}, titleNames); err != nil {
			return err
		}
		versionID, audioID, audioLanguage, subtitleID, err := recoveryPicks(ctx, api, token, titleIDs[set.RecoveryTitle])
		if err != nil {
			return fmt.Errorf("the recovery film %q: %w", set.RecoveryTitle, err)
		}
		row, tails, err := runRecoveryGate(ctx, ref, set, token, titleIDs[set.RecoveryTitle], versionID, audioID, audioLanguage, subtitleID)
		scanErrs = append(scanErrs, tails...)
		if err != nil {
			return err
		}
		rep.Gates = append(rep.Gates, row)
	}

	if set.wants("g4") {
		if err := requireTitles(titleIDs, []string{set.ResumeTitle}, titleNames); err != nil {
			return err
		}
		row, tails, err := runResumeGate(ctx, api, ref, set, token, tokenB, titleIDs)
		scanErrs = append(scanErrs, tails...)
		if err != nil {
			return err
		}
		rep.Gates = append(rep.Gates, row)
	}

	if set.wants("g5") {
		if err := requireTitles(titleIDs, []string{set.PrivacyTitle}, titleNames); err != nil {
			return err
		}
		privacyID := titleIDs[set.PrivacyTitle]
		rep.Checks = append(rep.Checks, probeNinthPlayback(ctx, api, token, privacyID))
		rep.Checks = append(rep.Checks, probeFifthSend(ctx, api, token, privacyID))
		rep.Checks = append(rep.Checks, probeMalformedCredential(ctx, api, privacyID))
		if otherToken != "" {
			rep.Checks = append(rep.Checks, probeCrossPerson(ctx, api, token, otherToken, privacyID))
		} else {
			rep.Checks = append(rep.Checks, check{
				ID: "privacy-cross-person-place", Status: "not-run",
				Detail: "no second-person token was given (--other-token-file)",
			})
		}
		saturation, tails := probeSaturation(ctx, ref, set, token, titleIDs, titleNames)
		scanErrs = append(scanErrs, tails...)
		rep.Checks = append(rep.Checks, saturation)
		// Revocation ends the pilot's credential, so it is asked after every
		// other check that uses it.
		if set.RevokeCommand != "" {
			rev := &commandRevoker{prefix: set.RevokeCommand, captured: &scanErrs}
			rep.Checks = append(rep.Checks, probeRevokedDevice(ctx, api, rev, token, privacyID))
		} else {
			rep.Checks = append(rep.Checks, check{
				ID: "privacy-revoked-device", Status: "not-run",
				Detail: "no operator account command was given (--revoke-command) to sign the pilot's device out",
			})
		}
		rep.Checks = append(rep.Checks, originalsCheck(set.FilmsDir, before, func() (map[string]fileState, error) {
			return snapshotOriginals(set.FilmsDir)
		}))
		rep.Checks = append(rep.Checks, leakCheck(set, scanErrs, api.AnswerBodies(), api.RefusalBodies(), credentials, titleNames))
	}

	if err := rep.write(set.Out); err != nil {
		return err
	}
	for _, gate := range rep.Gates {
		fmt.Printf("%s: %s (%d attempts, %d ok)\n", gate.ID, gate.Verdict, gate.Attempts, gate.OK)
	}
	for _, each := range rep.Checks {
		fmt.Printf("check %s: %s\n", each.ID, each.Status)
	}
	fmt.Printf("Wrote %s/results.json and %s/summary.md.\n", set.Out, set.Out)
	if problems := runProblems(rep, set.AllowNotRun); len(problems) > 0 {
		return fmt.Errorf("the run measured a miss or a failed or not-run question: %s", strings.Join(problems, "; "))
	}
	return nil
}

// runProblems names everything that makes a finished run not a clean one:
// a gate that missed its threshold, a check that failed, and — unless the
// run deliberately allowed partial questions — anything not run at all. The
// results are already written when this is asked; it only decides the
// process's exit.
func runProblems(rep report, allowNotRun bool) []string {
	var problems []string
	for _, gate := range rep.Gates {
		switch gate.Verdict {
		case "miss", "invalid", "incomparable", "rig-failed":
			problems = append(problems, "gate "+gate.ID+" "+gate.Verdict)
		case "not-run", "insufficient", unverifiedVerdict:
			if !allowNotRun {
				problems = append(problems, "gate "+gate.ID+" "+gate.Verdict)
			}
		}
	}
	for _, each := range rep.Checks {
		switch each.Status {
		case "fail":
			problems = append(problems, "check "+each.ID+" fail")
		case "not-run":
			if !allowNotRun {
				problems = append(problems, "check "+each.ID+" not-run")
			}
		}
	}
	return problems
}

// rigEvidence reads the log for the slow-worker rig: rig when any line
// carries its marker, notRig when devserver's worker pid lines are there and
// none does. A deployment's own log holds no pid lines: neither is known.
func rigEvidence(text string) (rig, notRig bool) {
	rig = strings.Contains(text, rigMarker)
	return rig, !rig && len(workerPIDs(text)) > 0
}

// deploymentVerdict is a gate's measured verdict when the log proves the
// deployment is not the rig, else unverifiedVerdict with a note that keeps
// the measured one. A command-mode run against a deployment lands here.
func deploymentVerdict(set runOptions, measured string) (string, string) {
	if set.NotRig {
		return measured, ""
	}
	return unverifiedVerdict, "measured " + measured + ", but the log shows no devserver worker without the rig, so nothing proves this deployment is not the slow-worker rig"
}

func requireTitles(titleIDs map[string]string, names []string, available []string) error {
	for _, name := range names {
		if _, found := titleIDs[name]; !found {
			return fmt.Errorf("the deployment has no film named %q: it has %s", name, strings.Join(available, ", "))
		}
	}
	return nil
}

// resolveColdTitles is the fresh copies the cold path plays: the named ones
// when given, else every film whose name starts with the prefix, in name
// order — each played once, so every start converts cold.
func resolveColdTitles(titleIDs map[string]string, names []string, set runOptions) ([]string, error) {
	chosen := set.ColdTitles
	if len(chosen) == 0 {
		prefix := set.ColdPrefix
		if prefix == "" {
			prefix = "Caldrevane Cold"
		}
		for _, name := range names {
			if strings.HasPrefix(name, prefix) {
				chosen = append(chosen, name)
			}
		}
	}
	for _, name := range chosen {
		if _, found := titleIDs[name]; !found {
			return nil, fmt.Errorf("the deployment has no cold film named %q", name)
		}
		if name == set.Direct || name == set.Conversion {
			return nil, fmt.Errorf("the cold film %q is also the --direct or --conversion film: a cold start must prove a conversion on a film nothing else played warm", name)
		}
	}
	if len(chosen) < set.Starts {
		return nil, fmt.Errorf("the cold path needs a fresh copy per start: %d starts asked, %d films match (%v)", set.Starts, len(chosen), chosen)
	}
	return chosen[:set.Starts], nil
}

func originalsCheck(dir string, before map[string]fileState, after func() (map[string]fileState, error)) check {
	if dir == "" {
		return check{
			ID: "originals-unchanged", Status: "not-run",
			Detail: "no --films-dir was given, so the originals could not be read before and after",
		}
	}
	if len(before) == 0 {
		return check{
			ID: "originals-unchanged", Status: "fail",
			Detail: "no originals were read under --films-dir before the run (0 files): an empty answer proves nothing about the originals",
		}
	}
	now, err := after()
	if err != nil {
		return check{ID: "originals-unchanged", Status: "fail", Detail: fmt.Sprintf("reading the originals after the run: %v", err)}
	}
	changed := changedOriginals(before, now)
	if len(changed) == 0 {
		return check{
			ID: "originals-unchanged", Status: "pass",
			Detail: fmt.Sprintf("%d originals unchanged in hash, size and time.", len(before)),
		}
	}
	// Counts and content hashes only: a real run's results may be published,
	// and an original's name is its title.
	var hashes []string
	for _, name := range changed {
		if len(hashes) >= 5 {
			break
		}
		if state, kept := now[name]; kept {
			hashes = append(hashes, state.Sum)
		} else if state, kept := before[name]; kept {
			hashes = append(hashes, state.Sum)
		}
	}
	return check{
		ID: "originals-unchanged", Status: "fail",
		Detail: fmt.Sprintf("%d of %d originals changed (sha256 of the changed files: %s)", len(changed), len(before), strings.Join(hashes, ", ")),
	}
}

// leakCheck scans the given log files, every answer body the client read
// (refusal bodies included), and everything else the run captured of errors
// for a credential or a link secret anywhere, and for a title in what a
// viewer could be shown: refusal bodies and captured errors. Answer bodies
// that legitimately carry titles (the Films list) are scanned for
// credentials and links alone.
func leakCheck(set runOptions, captured, bodies, refusals, credentials, titles []string) check {
	texts := map[string]string{}
	for index, spec := range set.Logs {
		_, path := logFileOf(spec)
		body, err := os.ReadFile(path)
		if err != nil {
			return check{ID: "no-leaks-in-logs-or-errors", Status: "fail", Detail: fmt.Sprintf("reading log %s: %v", path, err)}
		}
		texts[fmt.Sprintf("log-%d", index)] = string(body)
	}
	for index, text := range captured {
		if text != "" {
			texts[fmt.Sprintf("errors-%d", index)] = text
		}
	}
	for index, text := range refusals {
		texts[fmt.Sprintf("errors-refusal-%d", index)] = text
	}
	for index, text := range bodies {
		texts[fmt.Sprintf("body-%d", index)] = text
	}
	found := scanTexts(texts, credentials, titles, "errors-")
	if len(found) == 0 {
		return check{
			ID: "no-leaks-in-logs-or-errors", Status: "pass",
			Detail: fmt.Sprintf("no credential, media link or title found in %d log file(s), %d answer bodies or the run's captured errors.", len(set.Logs), len(bodies)),
		}
	}
	kinds := map[string]bool{}
	for _, each := range found {
		kinds[each.Kind] = true
	}
	var explained []string
	for kind := range kinds {
		explained = append(explained, kind)
	}
	sort.Strings(explained)
	return check{
		ID: "no-leaks-in-logs-or-errors", Status: "fail",
		Detail: fmt.Sprintf("%d leaks (%s) in the run's logs or errors; see the counts, the values are never published", len(found), strings.Join(explained, ", ")),
	}
}

// runCmd is the `run` subcommand's flags: the target, the credential files,
// the results folder, and how many starts each path is measured over.
func runCmd(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	var set runOptions
	var gatesText string
	var coldText string
	var sustainText string
	var extraText, saturationText string
	var logs stringList
	flags.StringVar(&set.Target, "target", "", "the deployment's address, e.g. http://localhost:8420")
	flags.StringVar(&set.TokenFile, "token-file", "", "the TV credential's file, outside the repository (required)")
	flags.StringVar(&set.TokenFileB, "token-file-b", "", "a second TV device's credential file, same person, for the resume gate")
	flags.StringVar(&set.OtherToken, "other-token-file", "", "a second person's TV credential file, for the privacy check")
	flags.StringVar(&set.ApproverFile, "approver-token-file", "", "a phone credential file that approves the TV codes itself, instead of waiting for a person")
	flags.StringVar(&set.OtherApprover, "other-approver-token-file", "", "the second person's phone credential file, approving their TV")
	flags.StringVar(&set.Out, "out", "", "the folder for results.json and summary.md (required)")
	flags.IntVar(&set.Starts, "starts", 30, "measured starts per startup path")
	flags.IntVar(&set.ResumeTrials, "resume-trials", 10, "paired cross-device resume trials")
	flags.StringVar(&gatesText, "gates", "g1,g4,g5", "the gates to run, comma-separated: g1 g2 g3 g4 g5")
	flags.StringVar(&set.Direct, "direct", "", "the direct-play film's name (default: the fixture matrix's F1)")
	flags.StringVar(&set.Conversion, "conversion", "", "the warm-conversion film's name (default: the fixture matrix's F2)")
	flags.StringVar(&coldText, "cold-titles", "", "the cold path's fresh films, comma-separated; each is played once")
	flags.StringVar(&set.ColdPrefix, "cold-prefix", "", "or the name prefix the fresh cold films share (default: the fixture matrix's F3 copies)")
	flags.StringVar(&set.ResumeTitle, "resume-title", "", "the resume gate's film (default: --direct)")
	flags.StringVar(&set.PrivacyTitle, "privacy-title", "", "the privacy and hard-limit probes' film (default: --direct)")
	flags.StringVar(&set.FilmsDir, "films-dir", "", "the folder holding the originals, hashed before and after the run")
	flags.Var(&logs, "log", "a server log file; may be given more than once. Give a deployment worker's file as worker-a=FILE (one file per worker pod) so its lines are credited to that worker")
	flags.DurationVar(&set.Timeout, "timeout", 60*time.Second, "how long one start may take before it counts as failed")
	flags.BoolVar(&set.AllowNotRun, "allow-not-run", false, "exit zero even when a gate or check was not run, for a deliberate partial run; a miss or a failure still exits non-zero")
	flags.DurationVar(&set.SignInWait, "sign-in-wait", 10*time.Minute, "how long to wait for a TV code to be approved")
	flags.StringVar(&set.BrowserDir, "browser-dir", "test/browser", "the browser tier's folder, whose node_modules drive the reference player")
	flags.StringVar(&set.HLSPath, "hls-js", "", "hls.js itself (default: under --browser-dir)")
	flags.StringVar(&set.RecoveryTitle, "recovery-title", "", "the recovery gate's film, with a sound track and an in-file text subtitle to pick (default: the fixture matrix's F5)")
	flags.StringVar(&sustainText, "sustain-titles", "", "the sustain gate's films, comma-separated, one conversion job per stream (default: the --cold-prefix copies)")
	flags.IntVar(&set.RecoveryTrials, "recovery-trials", 10, "worker-kill recovery trials")
	flags.DurationVar(&set.RecoveryWait, "recovery-wait", 20*time.Second, "how long after a kill to watch for the resumed frame")
	flags.DurationVar(&set.Duration, "duration", 20*time.Minute, "how long the sustain gate holds its highest sustaining step")
	flags.DurationVar(&set.StepWait, "step-wait", 15*time.Second, "how long each added stream is watched before the next is added")
	flags.IntVar(&set.MaxStreams, "max-streams", 8, "the most streams the sustain gate steps up to")
	flags.IntVar(&set.Workers, "workers", 0, "the deployment's worker count, declared for the sustain and recovery gates")
	flags.StringVar(&set.WorkerCPU, "worker-cpu", "", "cores each worker may use (1, 2.72, uncapped), published beside every sustain number (default: undeclared)")
	flags.StringVar(&set.ClientCPU, "client-cpu", "", "cores the sustain gate's reference player may use; a number caps it with systemd-run (default: undeclared)")
	flags.StringVar(&set.KillMode, "kill-mode", "", "how the recovery gate kills a worker: devserver (by pid, a devserver on this host) or command (--kill-command)")
	flags.StringVar(&set.KillCommand, "kill-command", "", "with --kill-mode command, the operator command that kills the named worker, with {worker} {job} {playback} filled in")
	flags.DurationVar(&set.RecoveryStart, "recovery-start", 30*time.Second, "where in the recovery film the first trial starts")
	flags.DurationVar(&set.RecoverySpacing, "recovery-spacing", 2*time.Minute, "how much further into the film each next trial starts, so it finds film no trial made")
	flags.DurationVar(&set.Frontier, "frontier", 4*time.Second, "the most buffer ahead the player may hold when the kill is issued")
	flags.DurationVar(&set.FrontierWait, "frontier-wait", 20*time.Second, "how long a trial plays waiting to get within --frontier of the made film")
	flags.StringVar(&set.BaselineResults, "baseline-results", "", "an earlier sustain run's results.json at the other worker count, for the ratio (a deployment baseline is compared on settings, network, films, quality and engine; what it cannot establish is reported as not compared)")
	flags.StringVar(&set.SubtitleCue, "subtitle-cue", "", "text the recovery gate's confirmed subtitle cue must contain, when the film's cues are known")
	flags.StringVar(&extraText, "extra-token-files", "", "more TV credential files, comma-separated, for sustain streams beyond one device's eight")
	flags.BoolVar(&set.Saturation, "saturation", false, "run the saturation probe, which steps up conversions until one is refused: only on a deployment set up for it")
	flags.StringVar(&saturationText, "saturation-titles", "", "the saturation probe's two-version films, comma-separated, one per stream (default: the Caldrevane Ladder titles)")
	flags.DurationVar(&set.SaturationHold, "saturation-hold", time.Minute, "how long the saturation probe holds its streams after the refusal")
	flags.StringVar(&set.RevokeCommand, "revoke-command", "", "the operator's account command prefix for signing the pilot's device out, e.g. a devserver's account command or 'jellyscale account --config FILE'; sign-out words are appended; without it the revocation check is not run")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("run takes no words: %v", flags.Args())
	}
	set.Logs = logs
	set.Gates = splitComma(gatesText)
	if coldText != "" {
		set.ColdTitles = splitComma(coldText)
	}
	if sustainText != "" {
		set.SustainTitles = splitComma(sustainText)
	}
	if extraText != "" {
		set.ExtraTokenFiles = splitComma(extraText)
	}
	if saturationText != "" {
		set.SaturationTitles = splitComma(saturationText)
	}
	return runGates(ctx, set)
}

func splitComma(text string) []string {
	var parts []string
	for _, part := range strings.Split(text, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return parts
}
