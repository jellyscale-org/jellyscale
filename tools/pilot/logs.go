// The operator log the gates read: a conversion's life by its job. The
// stream replica queues a job ("a conversion job was queued", naming the
// playback), a worker claims it ("transcode started", naming the worker that
// holds it), and a playback falling behind is warned by name. Against a
// disposable server the log is that server's own output, its lines prefixed
// with the role's label ("worker-1  | …") and a pid= line per worker; against
// a deployment it is the log the operator collected. Nothing here is written
// to a result beyond what the gates' own details count.
package main

import (
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const (
	msgJobQueued   = "a conversion job was queued"
	msgJobStarted  = "transcode started"
	msgJobFailed   = "transcode failed"
	msgHelperQueue = "a helper conversion job was queued"
)

// logRecord is one slog text line, cut down to the keys the gates read.
type logRecord struct {
	Label    string // The devserver role label ("worker-1"), or "".
	Msg      string
	Fields   map[string]string
	JobsLine string
}

var (
	labelPrefix = regexp.MustCompile(`^(worker(?:-[0-9]+)?|api|stream)\s*\|`)
	pidLine     = regexp.MustCompile(`(worker(?:-[0-9]+)?)\s+pid=([0-9]+)`)
	fieldJob    = regexp.MustCompile(`\bjob=([0-9]+)`)
	fieldWorker = regexp.MustCompile(`\bworker=("[^"]*"|\S+)`)
	fieldPlay   = regexp.MustCompile(`\bplayback=("[^"]*"|\S+)`)
	fieldHelper = regexp.MustCompile(`\bhelper=(true|false)`)
)

// parseLogText cuts every log line into its record: the devserver label when
// the line carries one, the message, and the job keys. The server logs JSON
// records; a collected deployment log may be the text handler's instead, and
// both cut the same way. A value the text handler quoted is unquoted; the
// keys the gates read never hold spaces of their own.
func parseLogText(text string) []logRecord {
	var records []logRecord
	for _, line := range strings.Split(text, "\n") {
		if record, ok := parseJSONLine(line); ok {
			records = append(records, record)
			continue
		}
		msg := ""
		if at := strings.Index(line, `msg=`); at >= 0 {
			rest := line[at+len("msg="):]
			if strings.HasPrefix(rest, `"`) {
				if end := strings.Index(rest[1:], `"`); end >= 0 {
					msg = rest[1 : 1+end]
				}
			} else if fields := strings.Fields(rest); len(fields) > 0 {
				msg = fields[0]
			}
		}
		if msg == "" {
			continue
		}
		record := logRecord{Msg: msg, Fields: map[string]string{}, JobsLine: line}
		if match := labelPrefix.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			record.Label = match[1]
		}
		if match := fieldJob.FindStringSubmatch(line); match != nil {
			record.Fields["job"] = match[1]
		}
		if match := fieldWorker.FindStringSubmatch(line); match != nil {
			record.Fields["worker"] = strings.Trim(match[1], `"`)
		}
		if match := fieldPlay.FindStringSubmatch(line); match != nil {
			record.Fields["playback"] = strings.Trim(match[1], `"`)
		}
		if match := fieldHelper.FindStringSubmatch(line); match != nil {
			record.Fields["helper"] = match[1]
		}
		records = append(records, record)
	}
	return records
}

// parseJSONLine reads one JSON log record, past a devserver label when the
// line carries one. The keys are read in their JSON types: job a number,
// helper a boolean, the rest strings.
func parseJSONLine(line string) (logRecord, bool) {
	body := strings.TrimSpace(line)
	label := ""
	if match := labelPrefix.FindStringSubmatch(body); match != nil {
		label = match[1]
		if at := strings.Index(body, "{"); at >= 0 {
			body = body[at:]
		}
	}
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
	record := logRecord{Label: label, Msg: msg, Fields: map[string]string{}, JobsLine: line}
	for _, key := range []string{"worker", "playback"} {
		if value, ok := decoded[key].(string); ok {
			record.Fields[key] = value
		}
	}
	if job, ok := decoded["job"].(float64); ok {
		record.Fields["job"] = strconv.FormatInt(int64(job), 10)
	}
	if helper, ok := decoded["helper"].(bool); ok {
		record.Fields["helper"] = strconv.FormatBool(helper)
	}
	return record, true
}

// readLogs reads every log file the operator named, whole: a gate's log is
// its own run's, and the files are small beside a run's hours.
func readLogs(paths []string) (string, error) {
	var text strings.Builder
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		text.Write(body)
		text.WriteByte('\n')
	}
	return text.String(), nil
}

// workerPIDs reads the devserver's own pid= lines: each worker's label
// ("worker-1") against the pid devserver started it with — systemd-run's
// when the worker is capped, which the killer resolves from there.
func workerPIDs(text string) map[string]int {
	pids := map[string]int{}
	for _, line := range strings.Split(text, "\n") {
		if match := pidLine.FindStringSubmatch(line); match != nil {
			if pid, err := strconv.Atoi(match[2]); err == nil {
				pids[match[1]] = pid
			}
		}
	}
	return pids
}

// countFallingBehind counts the fall-behind warnings in text: the log's own
// word for a conversion that cannot keep up with real time.
func countFallingBehind(text string) int {
	return strings.Count(text, "falling behind real time") + strings.Count(text, "fell behind real time")
}

// jobHolder is what the log says holds one job: the worker that started it
// (its host, never a helper), from the playback's queued record.
type jobHolder struct {
	JobID  int64
	Worker string // The claiming worker's replica id.
	Label  string // Its devserver label, when the log names it.
	Found  bool
}

// holderForPlayback finds, in records, the job one playback queued and the
// worker holding it now: the queued record names the playback and the job;
// the started record names the job and its worker. A helper's start never
// counts as the holder — the host is the worker a kill must find.
func holderForPlayback(records []logRecord, playbackID string) jobHolder {
	var jobID int64
	for _, record := range records {
		if record.Msg != msgJobQueued {
			continue
		}
		if record.Fields["playback"] == playbackID {
			jobID, _ = strconv.ParseInt(record.Fields["job"], 10, 64)
			break
		}
	}
	if jobID == 0 {
		return jobHolder{}
	}
	for _, record := range records {
		if record.Msg != msgJobStarted || record.Fields["helper"] == "true" {
			continue
		}
		if id, _ := strconv.ParseInt(record.Fields["job"], 10, 64); id == jobID {
			return jobHolder{JobID: jobID, Worker: record.Fields["worker"], Label: record.Label, Found: true}
		}
	}
	return jobHolder{JobID: jobID}
}

// takeoverOf says whether a worker other than holder started the holder's
// job after the log's text was read: a second host start for the same job is
// the surviving worker claiming what the killed one held.
func takeoverWorker(records []logRecord, jobID int64, holderWorker string) string {
	var last string
	for _, record := range records {
		if record.Msg != msgJobStarted || record.Fields["helper"] == "true" {
			continue
		}
		if id, _ := strconv.ParseInt(record.Fields["job"], 10, 64); id == jobID && record.Fields["worker"] != "" && record.Fields["worker"] != holderWorker {
			last = record.Fields["worker"]
		}
	}
	return last
}

// jobFailedInLog says whether the log records this job failing on a worker.
func jobFailedInLog(records []logRecord, jobID int64) bool {
	for _, record := range records {
		if record.Msg == msgJobFailed {
			if id, _ := strconv.ParseInt(record.Fields["job"], 10, 64); id == jobID {
				return true
			}
		}
	}
	return false
}
