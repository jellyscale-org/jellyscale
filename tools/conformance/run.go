// The run command: one target server, six flows, one report. It reads
// the target's live contract first — every assertion follows from it —
// then signs in as a TV device (its own code approved by a phone
// credential, or by a person at the printed address), browses, plays,
// reports, takes an HLS first frame in the reference player, and resumes
// across devices. The run succeeds when every exercised flow passed and
// no contract drift was found; the report is written either way.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"jellyscale/tools/internal/livecontract"
	"jellyscale/tools/internal/probeclient"
)

type runOptions struct {
	Target       string
	TokenFile    string
	TokenFileB   string
	ApproverFile string
	Out          string
	Title        string
	Timeout      time.Duration
	SignInWait   time.Duration
	BrowserDir   string
	HLSPath      string
	RunTimeout   time.Duration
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

func (set runOptions) validate() error {
	if set.Target == "" {
		return fmt.Errorf("give --target URL, the server to point the suite at")
	}
	if set.TokenFile == "" {
		return fmt.Errorf("give --token-file FILE, outside the repository, for the TV credential")
	}
	if repoPath(set.TokenFile) {
		return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", set.TokenFile)
	}
	if set.TokenFileB != "" && repoPath(set.TokenFileB) {
		return fmt.Errorf("the token file %s is inside the repository: keep credentials outside it", set.TokenFileB)
	}
	if set.ApproverFile != "" && repoPath(set.ApproverFile) {
		return fmt.Errorf("the approver token file %s is inside the repository: keep credentials outside it", set.ApproverFile)
	}
	if set.Out == "" {
		return fmt.Errorf("give --out DIR for report.json and report.md")
	}
	if set.Timeout <= 0 {
		return fmt.Errorf("--timeout is %v, want a positive bound for one start", set.Timeout)
	}
	if set.RunTimeout < 0 {
		return fmt.Errorf("--run-timeout is %v, want zero (no deadline) or a positive whole-run bound", set.RunTimeout)
	}
	return nil
}

func (set *runOptions) defaults() {
	if set.HLSPath == "" {
		set.HLSPath = filepath.Join(set.BrowserDir, "node_modules", "hls.js", "dist", "hls.min.js")
	}
}

// refusalRecorder is the client's reason sanitizer: it keeps the server's
// reason raw for the contract checks and admits it unchanged, so the
// checks — not a copied list — decide whether it may be published.
type refusalRecorder struct {
	reasons []string
}

func (rec *refusalRecorder) admit(reason string) string {
	rec.reasons = append(rec.reasons, reason)
	return reason
}

// suite carries one run: the client, the live contract, the reference
// player, and everything the flows record on their way.
type suite struct {
	set      runOptions
	api      *probeclient.Client
	doc      *livecontract.Document
	version  string
	recorder *refusalRecorder
	refusali []string // drift problems from refusals already checked per operation.
	ref      *probeclient.Player
}

func newSuite(set runOptions) *suite {
	recorder := &refusalRecorder{}
	api := probeclient.NewClient(set.Target)
	api.ReasonSanitizer = recorder.admit
	api.RequestTimeout = set.Timeout
	return &suite{
		set: set, api: api, recorder: recorder,
		ref: &probeclient.Player{
			Target: set.Target, BrowserDir: set.BrowserDir, HLSPath: set.HLSPath, Timeout: set.Timeout,
		},
	}
}

// noteRefusal checks one refusal from operation opID against the live
// contract and keeps any drift beside the run's other problems.
func (run *suite) noteRefusal(opID string, status int, reasonName, action string) {
	run.refusali = append(run.refusali, checkRefusal(run.doc, opID, status, reasonName, action)...)
}

// noteLastRefusal checks the most recent HTTP refusal the client
// recorded — its status, reason and the action the server actually sent
// — against operation opID.
func (run *suite) noteLastRefusal(opID string) {
	records := run.api.RefusalRecords()
	if len(records) == 0 {
		return
	}
	last := records[len(records)-1]
	run.noteRefusal(opID, last.Status, last.Reason, last.Action)
}

// refusalDetail is a flow detail's refusal clause: the reason when the
// live contract publishes it, a plain placeholder otherwise.
func (run *suite) refusalDetail(reasonName string) string {
	if reasonName == "" {
		return ""
	}
	return "refused: " + knownReason(run.doc, reasonName)
}

func (run *suite) signIn(ctx context.Context, tokenFile, approverFile, deviceName string) (string, error) {
	signInCtx, cancel := context.WithTimeout(ctx, run.set.SignInWait)
	defer cancel()
	return run.api.EnsureToken(signInCtx, tokenFile, approverFile, deviceName)
}

// signInFresh is signIn without the reuse: the sign-in flow itself is
// exercised by earning a new credential every run.
func (run *suite) signInFresh(ctx context.Context, tokenFile, approverFile, deviceName string) (string, error) {
	signInCtx, cancel := context.WithTimeout(ctx, run.set.SignInWait)
	defer cancel()
	return run.api.FreshToken(signInCtx, tokenFile, approverFile, deviceName)
}

func passFlow(id, detail string) flowResult {
	return flowResult{ID: id, Exercised: true, Result: "pass", Detail: detail}
}

func failFlow(id, detail string) flowResult {
	return flowResult{ID: id, Exercised: true, Result: "fail", Detail: detail}
}

// notExercisedFlow is a flow the run never attempted — a prerequisite
// flow failed, or a flag it needs was not given. It is written
// exercised=false and never reads as passed; the run still exits
// non-zero (see report.failedProblems), naming it as not exercised.
func notExercisedFlow(id, detail string) flowResult {
	return flowResult{ID: id, Exercised: false, Result: "not-exercised", Detail: detail}
}

func runSuite(ctx context.Context, set runOptions) error {
	set.defaults()
	if err := set.validate(); err != nil {
		return err
	}
	if set.RunTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, set.RunTimeout)
		defer cancel()
	}
	run := newSuite(set)
	rep := newReport(set.Target)

	doc, version, err := fetchContract(ctx, run.api)
	if doc != nil {
		run.doc = doc
	}
	if version != "" {
		run.version, run.ref.Version = version, version
		rep.Contract = version
	}
	var contractErr error
	if err != nil {
		contractErr = err
	}

	token, signInFlow := run.flowSignIn(ctx)
	titleID, _, browseFlow := run.flowBrowse(ctx, token)
	played, playFlow, reportFlow := run.flowPlayAndReport(ctx, token, titleID)
	hlsFlow := run.flowHLS(ctx, token, titleID)
	resumeFlow := run.flowResume(ctx, token, titleID, played)

	rep.Flows = []flowResult{signInFlow, browseFlow, playFlow, reportFlow, hlsFlow, resumeFlow}
	rep.ContractChecks = run.contractChecks(contractErr)

	if err := rep.write(set.Out); err != nil {
		return err
	}
	for _, flow := range rep.Flows {
		fmt.Printf("flow %s: %s\n", flow.ID, flow.Result)
	}
	for _, check := range rep.ContractChecks {
		fmt.Printf("contract check %s: %s\n", check.ID, check.Result)
	}
	fmt.Printf("%s\n", disclaimer)
	fmt.Printf("Wrote %s/report.json and %s/report.md.\n", set.Out, set.Out)
	if problems := rep.failedProblems(); len(problems) > 0 {
		return fmt.Errorf("the suite did not pass clean: %s", strings.Join(problems, "; "))
	}
	return nil
}

// flowSignIn exercises bearer TV sign-in by earning a fresh credential
// every run — never reusing the token file's, which would pass while
// every tv-sign-in endpoint is broken. The code is approved by the
// phone credential of --approver-token-file, or by a person at the
// printed address (FreshToken prints it and polls).
func (run *suite) flowSignIn(ctx context.Context) (string, flowResult) {
	token, err := run.signInFresh(ctx, run.set.TokenFile, run.set.ApproverFile, "Conformance A")
	if err != nil {
		detail := "TV sign-in did not complete"
		if len(run.recorder.reasons) > 0 {
			detail += "; " + run.refusalDetail(run.recorder.reasons[len(run.recorder.reasons)-1])
		}
		return "", failFlow("bearer-tv-sign-in", detail)
	}
	if !run.api.Valid(ctx, token) {
		run.noteLastRefusal("me")
		return token, failFlow("bearer-tv-sign-in", "the credential does not sign in (GET me refused)")
	}
	return token, passFlow("bearer-tv-sign-in", "a fresh TV sign-in completed; credential held only in the token file")
}

// flowBrowse exercises browse: the films list is read to its end and the
// chosen title's details with its versions. The title is --title's name
// when given, else the first film the server lists.
func (run *suite) flowBrowse(ctx context.Context, token string) (string, int, flowResult) {
	if token == "" {
		return "", 0, notExercisedFlow("browse", "not reached: no credential from bearer-tv-sign-in")
	}
	films, err := run.api.Films(ctx, token)
	if err != nil {
		return "", 0, failFlow("browse", "listing films failed")
	}
	if len(films) == 0 {
		return "", 0, failFlow("browse", "the server lists no films: nothing to play")
	}
	chosen := films[0]
	if run.set.Title != "" {
		found := false
		for _, film := range films {
			if film.Name == run.set.Title {
				chosen, found = film, true
				break
			}
		}
		if !found {
			return "", 0, failFlow("browse", fmt.Sprintf("the server has no film named by --title among its %d films", len(films)))
		}
	}
	versions, err := run.api.TitleTracks(ctx, token, chosen.ID)
	if err != nil {
		return chosen.ID, 0, failFlow("browse", "reading the title's details failed")
	}
	if len(versions) == 0 {
		return chosen.ID, 0, failFlow("browse", "the title has no versions")
	}
	return chosen.ID, len(versions), passFlow("browse", fmt.Sprintf("listed %d films; the chosen title has %d versions", len(films), len(versions)))
}

// flowPlayAndReport exercises Play and reports on one playback: Play
// answers 201 with a link and how it plays, a report five seconds past
// the start (or halfway on a shorter film) is acknowledged, and the
// playback is ended. The started playback is returned for the resume
// flow's lengths; it is ended here regardless.
func (run *suite) flowPlayAndReport(ctx context.Context, token, titleID string) (probeclient.Playback, flowResult, flowResult) {
	if titleID == "" {
		return probeclient.Playback{}, notExercisedFlow("play", "not reached: browse chose no title"), notExercisedFlow("reports", "not reached: Play never started")
	}
	started, reasonName, _, err := run.api.Play(ctx, token, titleID, nil, []string{"file", "hls"})
	if err != nil {
		return started, failFlow("play", "Play did not answer"), notExercisedFlow("reports", "not reached: Play never started")
	}
	if reasonName != "" {
		run.noteLastRefusal("startPlayback")
		return started, failFlow("play", run.refusalDetail(reasonName)), notExercisedFlow("reports", "not reached: Play was refused")
	}
	if started.ID == "" || started.Link == "" || started.Delivery == "" || started.LengthMs <= 0 {
		return started, failFlow("play", "Play answered without the link, delivery and length the contract's answer carries"), notExercisedFlow("reports", "not reached: Play's answer was incomplete")
	}
	playRow := passFlow("play", fmt.Sprintf("answered 201, delivery %s", started.Delivery))

	positionMs := started.StartMs + 5000
	if positionMs >= started.LengthMs {
		positionMs = started.LengthMs / 2
	}
	reportReason, reportStatus, reportErr := run.api.Report(ctx, token, started.ID, positionMs, true)
	endStatus, endErr := run.api.End(ctx, token, started.ID)
	var problems []string
	switch {
	case reportErr != nil:
		problems = append(problems, "reporting the position did not answer")
	case reportStatus != 204:
		run.noteLastRefusal("reportPlayback")
		if reportReason != "" {
			problems = append(problems, run.refusalDetail(reportReason))
		} else {
			problems = append(problems, fmt.Sprintf("report answered %d, want 204", reportStatus))
		}
	}
	switch {
	case endErr != nil:
		problems = append(problems, "ending the playback could not be confirmed (the ask failed)")
	case endStatus != 204 && endStatus != 200:
		run.noteLastRefusal("endPlayback")
		problems = append(problems, fmt.Sprintf("ending the playback answered %d, want 204", endStatus))
	}
	if len(problems) > 0 {
		return started, playRow, failFlow("reports", strings.Join(problems, "; "))
	}
	return started, playRow, passFlow("reports", fmt.Sprintf("a paused report was acknowledged (204) and the playback ended (%d)", endStatus))
}

// flowHLS exercises the HLS first frame: in the reference player, a
// device offering only HLS presents its first frame, and the delivery the
// server chose is HLS.
func (run *suite) flowHLS(ctx context.Context, token, titleID string) flowResult {
	if titleID == "" {
		return notExercisedFlow("hls-first-frame", "not reached: browse chose no title")
	}
	if err := run.ref.CheckBrowserTools(ctx); err != nil {
		return notExercisedFlow("hls-first-frame", "the browser tools to run the reference player are not available")
	}
	outcomes, _, err := run.ref.Play(ctx, []probeclient.PlayJob{{
		ID: "hls-first-frame", TitleID: titleID, Token: token,
		TimeoutMs: run.set.Timeout.Milliseconds(), Delivery: []string{"hls"},
	}})
	if err != nil || len(outcomes) != 1 {
		return failFlow("hls-first-frame", "the reference player did not answer")
	}
	outcome := outcomes[0]
	if !outcome.OK {
		reasonName := playerRefusalReason(outcome.Reason)
		if reasonName != "" {
			run.noteRefusal("startPlayback", 0, reasonName, "")
			return failFlow("hls-first-frame", run.refusalDetail(reasonName))
		}
		return failFlow("hls-first-frame", "the first frame did not present ("+outcome.Reason+")")
	}
	if outcome.Delivery != "hls" {
		return failFlow("hls-first-frame", fmt.Sprintf("the server sent %s to an HLS-only device statement, not HLS", outcome.Delivery))
	}
	return passFlow("hls-first-frame", fmt.Sprintf("HLS first frame presented in %d ms at position %d ms", outcome.Ms, outcome.PositionMs))
}

// flowResume exercises cross-device resume: device A reports a place and
// ends, device B presses Play with no start of its own, and B's presented
// first frame must land within 5 s of A's acknowledged report. The actual
// delta is always reported.
func (run *suite) flowResume(ctx context.Context, token, titleID string, played probeclient.Playback) flowResult {
	if run.set.TokenFileB == "" {
		return notExercisedFlow("cross-device-resume", "give --token-file-b FILE for a second TV device of the same person")
	}
	if titleID == "" || played.LengthMs <= 0 {
		return notExercisedFlow("cross-device-resume", "not reached: Play gave no length to report against")
	}
	tokenB, err := run.signIn(ctx, run.set.TokenFileB, run.set.ApproverFile, "Conformance B")
	if err != nil {
		return failFlow("cross-device-resume", "the second device did not sign in")
	}
	if token == tokenB {
		return failFlow("cross-device-resume", "both token files hold the same credential: resume across devices was not exercised")
	}
	deviceA, errA := run.api.CurrentDevice(ctx, token)
	deviceB, errB := run.api.CurrentDevice(ctx, tokenB)
	if errA != nil || errB != nil {
		return failFlow("cross-device-resume", "could not confirm the two credentials are different devices (listing a credential's devices failed): resume across devices was not exercised")
	}
	if deviceA == deviceB {
		return failFlow("cross-device-resume", "both token files are the same device: resume across devices was not exercised")
	}
	started, reasonName, _, err := run.api.Play(ctx, token, titleID, nil, []string{"file", "hls"})
	if err != nil {
		return failFlow("cross-device-resume", "device A did not start a playback to report from")
	}
	if reasonName != "" {
		run.noteLastRefusal("startPlayback")
		return failFlow("cross-device-resume", run.refusalDetail(reasonName))
	}
	positionMs := started.LengthMs * 3 / 5
	if positionMs <= started.StartMs {
		positionMs = started.LengthMs / 2
	}
	_, reportStatus, err := run.api.Report(ctx, token, started.ID, positionMs, true)
	if err != nil || reportStatus != 204 {
		run.api.End(ctx, token, started.ID)
		run.noteLastRefusal("reportPlayback")
		return failFlow("cross-device-resume", "device A's report was not acknowledged")
	}
	if err := run.ref.CheckBrowserTools(ctx); err != nil {
		run.api.End(ctx, token, started.ID)
		return notExercisedFlow("cross-device-resume", "the browser tools to run the reference player are not available")
	}
	outcomes, _, err := run.ref.Play(ctx, []probeclient.PlayJob{{
		ID: "cross-device-resume", TitleID: titleID, Token: tokenB,
		TimeoutMs: run.set.Timeout.Milliseconds(),
	}})
	run.api.End(ctx, token, started.ID)
	if err != nil || len(outcomes) != 1 {
		return failFlow("cross-device-resume", "device B's player did not answer")
	}
	outcome := outcomes[0]
	if !outcome.OK {
		reasonName := playerRefusalReason(outcome.Reason)
		if reasonName != "" {
			run.noteRefusal("startPlayback", 0, reasonName, "")
			return failFlow("cross-device-resume", run.refusalDetail(reasonName))
		}
		return failFlow("cross-device-resume", "device B's first frame did not present ("+outcome.Reason+")")
	}
	delta := outcome.PositionMs - positionMs
	if delta < 0 {
		delta = -delta
	}
	detail := fmt.Sprintf("device A reported %d ms; device B presented at %d ms; delta %d ms", positionMs, outcome.PositionMs, delta)
	if delta > 5000 {
		return failFlow("cross-device-resume", detail+": beyond the 5 s resume bound")
	}
	return passFlow("cross-device-resume", detail)
}

// contractChecks strikes the run's contract account: the live document's
// operations, its agreement with itself, the suite's request shape
// against its schemas, and every refusal the run actually met.
func (run *suite) contractChecks(contractErr error) []checkResult {
	if run.doc == nil {
		return []checkResult{
			{ID: "contract-operations", Result: "fail", Detail: "the live contract could not be read: " + contractErr.Error()},
			{ID: "contract-completeness", Result: "fail", Detail: "not checked: no contract was read"},
			{ID: "contract-request-shapes", Result: "fail", Detail: "not checked: no contract was read"},
			{ID: "contract-refusals-observed", Result: "fail", Detail: "not checked: no contract was read"},
		}
	}
	row := func(id string, problems []string) checkResult {
		if len(problems) == 0 {
			return checkResult{ID: id, Result: "pass"}
		}
		return checkResult{ID: id, Result: "fail", Detail: strings.Join(problems, "; ")}
	}
	observed := append([]string{}, run.refusali...)
	for _, reasonName := range run.recorder.reasons {
		if _, found := run.doc.Reasons[reasonName]; !found {
			observed = append(observed, fmt.Sprintf("a refusal carried a reason the live contract does not publish (%d such refusals in all)", countOutside(run.doc, run.recorder.reasons)))
			break
		}
	}
	return []checkResult{
		row("contract-operations", checkOperations(run.doc, run.version)),
		row("contract-completeness", checkCompleteness(run.doc)),
		row("contract-request-shapes", checkRequestShape(run.doc)),
		row("contract-refusals-observed", observed),
	}
}

func countOutside(doc *livecontract.Document, reasons []string) int {
	count := 0
	for _, reasonName := range reasons {
		if _, found := doc.Reasons[reasonName]; !found {
			count++
		}
	}
	return count
}

// runCmd is the `run` subcommand's flags.
func runCmd(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	var set runOptions
	flags.StringVar(&set.Target, "target", "", "the server's address, e.g. http://localhost:8420")
	flags.StringVar(&set.TokenFile, "token-file", "", "the TV credential's file, outside the repository (required)")
	flags.StringVar(&set.TokenFileB, "token-file-b", "", "a second TV device's credential file, same person, for cross-device resume")
	flags.StringVar(&set.ApproverFile, "approver-token-file", "", "a phone credential file that approves the TV codes itself, instead of waiting for a person")
	flags.StringVar(&set.Out, "out", "", "the folder for report.json and report.md (required)")
	flags.StringVar(&set.Title, "title", "", "the film to play, by name (default: the first film the server lists)")
	flags.DurationVar(&set.Timeout, "timeout", 60*time.Second, "how long one start may take before the flow fails")
	flags.DurationVar(&set.SignInWait, "sign-in-wait", 10*time.Minute, "how long to wait for a TV code to be approved")
	flags.DurationVar(&set.RunTimeout, "run-timeout", 30*time.Minute, "one deadline for the whole run, under every flow's context (0 means none)")
	flags.StringVar(&set.BrowserDir, "browser-dir", "test/browser", "the browser tier's folder, whose node_modules drive the reference player")
	flags.StringVar(&set.HLSPath, "hls-js", "", "hls.js itself (default: under --browser-dir)")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("run takes no words: %v", flags.Args())
	}
	return runSuite(ctx, set)
}
