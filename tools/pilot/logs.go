// The operator log the gates read: a conversion's life by its job. The
// stream replica queues a job ("a conversion job was queued", naming the
// playback) or joins a playback to one; a worker claims it ("transcode
// started", naming the worker that holds it and whether it copies or
// re-encodes); the job ends ("transcode ended", "interrupted", "failed"); and
// a playback falling behind is warned by name. A worker that dies logs no
// end: its job's lease lapses and the playback's next request queues a new
// job, under a new id, that another worker starts. Against a disposable
// server the log is that server's own output, its lines prefixed with the
// role's label ("worker-1  | …") and a pid= line per worker; against a
// deployment it is the log the operator collected. Nothing here is written
// to a result beyond what the gates' own details count.
package main

import (
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	msgJobQueued  = "a conversion job was queued"
	msgJobJoined  = "a playback joined a conversion job"
	msgJobStarted = "transcode started"
	msgJobFailed  = "transcode failed"
	msgJobSlow    = "transcode is slower than real time, so playback will stall"
)

// jobEnds are the records after which a job holds nothing: it finished,
// was stopped, or failed.
var jobEnds = map[string]bool{
	"transcode ended": true, "transcode interrupted": true, msgJobFailed: true,
	"transcode has nothing left to make": true,
}

// behindPrefixes begin the playback service's falling-behind warnings, each
// naming its playback.
var behindPrefixes = []string{"a conversion is falling behind real time", "a conversion fell behind real time"}

// logRecord is one log line, cut down to the keys the gates read.
type logRecord struct {
	Label  string // The devserver role label ("worker-1"), or "".
	Msg    string
	Fields map[string]string
	Time   time.Time // The record's own time; zero when it carried none.
	// Proc is the process devserver had last started under Label when the
	// line was printed: the process that logged it.
	Proc startedProcess
}

var (
	// A label prefix is a devserver role label or the worker label an
	// operator gave a deployment log file with --log worker=FILE (see readLogs).
	labelPrefix = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)\s*\|`)
	pidLine     = regexp.MustCompile(`^(worker(?:-[0-9]+)?) pid=([0-9]+) start=(\S+)(?: rig-slow-worker: on)?$`)
	textField   = regexp.MustCompile(`\b(time|job|worker|playback|helper|spec|copy|fault|start|output_version|reason|cause|fix|title|version|memory_mib|parent|cores|processors|before|after|source|evidence|pod)=("[^"]*"|\S+)`)
)

// parseLogText cuts every log line into its record: the devserver label when
// the line carries one, the process that printed it, the message, its time,
// and the job keys. The server logs JSON records; a collected deployment log
// may be the text handler's instead, and both cut the same way.
func parseLogText(text string) []logRecord {
	var records []logRecord
	procs := map[string]startedProcess{}
	for _, line := range strings.Split(text, "\n") {
		body := strings.TrimSpace(line)
		if label, started, ok := parsePIDLine(body); ok {
			procs[label] = started
			continue
		}
		label := ""
		if match := labelPrefix.FindStringSubmatch(body); match != nil {
			label = match[1]
			body = strings.TrimSpace(body[len(match[0]):])
		}
		record, ok := parseJSONLine(body)
		if !ok {
			record, ok = parseTextLine(body)
		}
		if ok {
			record.Label = label
			if label != "" {
				record.Proc = procs[label]
			}
			record.Time, _ = time.Parse(time.RFC3339Nano, record.Fields["time"])
			records = append(records, record)
		}
	}
	return records
}

// parseJSONLine reads one JSON record's keys in their JSON types: job a
// number, helper and copy booleans, the rest strings.
func parseJSONLine(body string) (logRecord, bool) {
	if !strings.HasPrefix(body, "{") {
		return logRecord{}, false
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		return logRecord{}, false
	}
	msg, _ := decoded["msg"].(string)
	if msg == "" {
		return logRecord{}, false
	}
	record := logRecord{Msg: msg, Fields: map[string]string{}}
	for key, value := range decoded {
		switch typed := value.(type) {
		case string:
			record.Fields[key] = typed
		case float64:
			record.Fields[key] = strconv.FormatFloat(typed, 'f', -1, 64)
		case bool:
			record.Fields[key] = strconv.FormatBool(typed)
		}
	}
	return record, true
}

// parseTextLine reads one text-handler record. A value the handler quoted
// is unquoted; the keys read here never hold spaces of their own.
func parseTextLine(body string) (logRecord, bool) {
	at := strings.Index(body, "msg=")
	if at < 0 {
		return logRecord{}, false
	}
	rest := body[at+len("msg="):]
	msg := ""
	if strings.HasPrefix(rest, `"`) {
		if end := strings.Index(rest[1:], `"`); end >= 0 {
			msg = rest[1 : 1+end]
		}
	} else if fields := strings.Fields(rest); len(fields) > 0 {
		msg = fields[0]
	}
	if msg == "" {
		return logRecord{}, false
	}
	record := logRecord{Msg: msg, Fields: map[string]string{}}
	for _, match := range textField.FindAllStringSubmatch(body, -1) {
		record.Fields[match[1]] = strings.Trim(match[2], `"`)
	}
	return record, true
}

var workerLabelToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// logFileOf splits one --log value into the worker label it names and its
// file: "worker-a=/path/a.log" is worker-a's file; a plain path names none.
// On a deployment each worker pod's log is collected separately
// (kubectl logs <pod>), so the label is how its lines keep their worker.
func logFileOf(spec string) (label, path string) {
	if at := strings.Index(spec, "="); at > 0 && workerLabelToken.MatchString(spec[:at]) {
		return spec[:at], spec[at+1:]
	}
	return "", spec
}

// readLogs reads every log file the operator named, whole: a gate's log is
// its own run's, and the files are small beside a run's hours. Lines of a
// file named with a worker label are prefixed with that label, so record
// parsing credits them to that worker; lines a file already labels (a
// devserver log) keep their own.
func readLogs(paths []string) (string, error) {
	var text strings.Builder
	for _, spec := range paths {
		label, path := logFileOf(spec)
		body, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if label == "" {
			text.Write(body)
		} else {
			for _, line := range strings.Split(strings.TrimSuffix(string(body), "\n"), "\n") {
				trimmed := strings.TrimSpace(line)
				if trimmed != "" && !labelPrefix.MatchString(trimmed) && !pidLine.MatchString(trimmed) {
					text.WriteString(label + " | " + line)
				} else {
					text.WriteString(line)
				}
				text.WriteByte('\n')
			}
		}
		text.WriteByte('\n')
	}
	return text.String(), nil
}

// startedProcess is a worker process as devserver started it: its pid and
// the kernel's start time of that pid, which tells it from a later process
// the kernel gave the same pid.
type startedProcess struct {
	PID   int
	Start string
}

// workerPIDs reads the devserver's own pid= lines: each worker's label
// ("worker-1") against the process devserver last started under it —
// systemd-run's when the worker is capped, which the killer resolves from
// there. A respawned worker prints a new line; the latest one stands.
func workerPIDs(text string) map[string]startedProcess {
	pids := map[string]startedProcess{}
	for _, line := range strings.Split(text, "\n") {
		if label, started, ok := parsePIDLine(strings.TrimSpace(line)); ok {
			pids[label] = started
		}
	}
	return pids
}

func parsePIDLine(line string) (string, startedProcess, bool) {
	match := pidLine.FindStringSubmatch(line)
	if match == nil {
		return "", startedProcess{}, false
	}
	pid, err := strconv.Atoi(match[2])
	if err != nil {
		return "", startedProcess{}, false
	}
	return match[1], startedProcess{PID: pid, Start: match[3]}, true
}

// jobHolder is the worker holding one job, as its start record says.
type jobHolder struct {
	JobID  string
	Worker string         // The claiming worker's replica id.
	Label  string         // Its devserver label, when the log names it.
	Spec   string         // The spec it makes: the version, picks and settings.
	Copy   bool           // Whether it copies the picture rather than re-encoding it.
	Proc   startedProcess // The devserver process that logged the start, when known.
	Time   time.Time      // When the start was logged; zero when the record carried no time.
	Found  bool
}

func holderOf(record logRecord) jobHolder {
	return jobHolder{JobID: record.Fields["job"], Worker: record.Fields["worker"], Label: record.Label,
		Spec: record.Fields["spec"], Copy: record.Fields["copy"] == "true", Proc: record.Proc, Time: record.Time, Found: true}
}

// playbackJobs is every job the log ties to playbackID: queued for it or
// joined by it.
func playbackJobs(records []logRecord, playbackID string) map[string]bool {
	jobs := map[string]bool{}
	for _, record := range records {
		if (record.Msg == msgJobQueued || record.Msg == msgJobJoined) && record.Fields["playback"] == playbackID {
			jobs[record.Fields["job"]] = true
		}
	}
	return jobs
}

// asksPicture says whether record queued a picture for playbackID or joined
// it to one. A playback on separate streams has a sound job too, logged the
// same way but for its kind.
func asksPicture(record logRecord, playbackID string) bool {
	return (record.Msg == msgJobQueued || record.Msg == msgJobJoined) && record.Fields["playback"] == playbackID && record.Fields["kind"] != "audio"
}

// currentJob is the picture job playbackID asked for last: the job of the last
// record that queued it for the playback or joined the playback to it.
// Every earlier job is history: a seek or a lapse replaced it.
func currentJob(records []logRecord, playbackID string) string {
	job := ""
	for _, record := range records {
		if asksPicture(record, playbackID) {
			job = record.Fields["job"]
		}
	}
	return job
}

// currentHolder is the worker holding playbackID's conversion now: the last
// host start (never a helper's) of the playback's current job, with no end
// record after it. The same job started again elsewhere replaces an earlier
// holder; a job that ended holds nothing, and no earlier job ever holds.
// The start is looked for anywhere in the log, not only after the queue
// record: the worker and the stream replica print side by side.
func currentHolder(records []logRecord, playbackID string) jobHolder {
	job := currentJob(records, playbackID)
	var holder jobHolder
	for _, record := range records {
		switch {
		case job == "" || record.Fields["job"] != job:
		case record.Msg == msgJobStarted && record.Fields["helper"] != "true":
			holder = holderOf(record)
		case jobEnds[record.Msg]:
			holder = jobHolder{}
		}
	}
	return holder
}

// takeover is the host start, among records[from:] (those read after the
// kill), of a job of playbackID — the killed one restarted or a new one
// under a new id — by a worker other than the killed one, making the same
// spec. A respawn of the killed worker under its devserver label is not
// spare capacity and is not one. The start is evidence only by its own
// time, strictly after killAt and before resumeAt (the resumed frame): an
// untimestamped start, or one logged after the frame, comes back as
// unproven, never as found.
func takeover(records []logRecord, from int, playbackID string, killed jobHolder, killAt, resumeAt time.Time) (found jobHolder, unproven bool) {
	jobs := playbackJobs(records, playbackID)
	for _, record := range records[min(from, len(records)):] {
		if record.Msg != msgJobStarted || record.Fields["helper"] == "true" || !jobs[record.Fields["job"]] {
			continue
		}
		worker := record.Fields["worker"]
		if worker == "" || worker == killed.Worker || (killed.Label != "" && record.Label == killed.Label) {
			continue
		}
		if killed.Spec != "" && record.Fields["spec"] != killed.Spec {
			continue
		}
		if record.Time.IsZero() || !record.Time.After(killAt) || !record.Time.Before(resumeAt) {
			unproven = true
			continue
		}
		return holderOf(record), false
	}
	return jobHolder{}, unproven
}

// filmFailed says whether records[from:] hold a failure of a job of
// playbackID that the worker blamed on the film: the source could not be
// made again, which no spare worker mends.
func filmFailed(records []logRecord, from int, playbackID string) bool {
	jobs := playbackJobs(records, playbackID)
	for _, record := range records[min(from, len(records)):] {
		if record.Msg == msgJobFailed && jobs[record.Fields["job"]] && strings.HasPrefix(record.Fields["fault"], "the film") {
			return true
		}
	}
	return false
}

// coldReencode says why playbackID's conversion is not a cold re-encode,
// or "" when it is. The playback's first picture job record must queue a job (a
// joined job was someone else's, warm) at segment 0, where every sustain
// stream starts: the server asks the store before it queues, so a job
// queued later than 0 means the store already held the start. No record of
// the job's spec may come before it under another job (that spec was made
// before), and its host start must re-encode the picture.
//
// shortcut: segments made before the log began, past segment 0, are not
// seen; the gate asks for fresh copies and a fresh log for that reason.
func coldReencode(records []logRecord, playbackID string) string {
	first := -1
	for index, record := range records {
		if asksPicture(record, playbackID) {
			first = index
			break
		}
	}
	if first < 0 || records[first].Msg != msgJobQueued {
		return "warm"
	}
	queued := records[first]
	job, spec := queued.Fields["job"], queued.Fields["spec"]
	if queued.Fields["start"] != "0" {
		return "cached-start"
	}
	for _, record := range records[:first] {
		// Only a job's record says film was made; the api names the spec too.
		if spec != "" && record.Fields["spec"] == spec && record.Fields["job"] != "" && record.Fields["job"] != job {
			return "made-before"
		}
	}
	for _, record := range records {
		if record.Msg == msgJobStarted && record.Fields["helper"] != "true" && record.Fields["job"] == job {
			if record.Fields["copy"] == "true" {
				return "copy"
			}
			return ""
		}
	}
	return "never-started"
}

// outputVersions is the distinct engine output versions the given
// playbacks' queued jobs make, sorted: a run's encodes are like for like
// only when they are one.
func outputVersions(records []logRecord, playbacks map[string]bool) []string {
	seen := map[string]bool{}
	for _, record := range records {
		if record.Msg == msgJobQueued && playbacks[record.Fields["playback"]] {
			seen[record.Fields["output_version"]] = true
		}
	}
	var versions []string
	for version := range seen {
		versions = append(versions, version)
	}
	sort.Strings(versions)
	return versions
}

// behindWarnings counts, among records[from:], the falling-behind warnings
// of the given playbacks and the slower-than-real-time warnings of their
// jobs: what the run's own streams were told, and nothing of anyone else's.
func behindWarnings(records []logRecord, from int, playbacks map[string]bool) int {
	jobs := map[string]bool{}
	for playback := range playbacks {
		for job := range playbackJobs(records, playback) {
			jobs[job] = true
		}
	}
	count := 0
	for _, record := range records[min(from, len(records)):] {
		switch {
		case record.Msg == msgJobSlow && jobs[record.Fields["job"]]:
			count++
		case playbacks[record.Fields["playback"]]:
			for _, prefix := range behindPrefixes {
				if strings.HasPrefix(record.Msg, prefix) {
					count++
				}
			}
		}
	}
	return count
}
