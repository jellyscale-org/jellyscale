package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
)

// main only dispatches to a role or an operator command. Each one lives in its
// own file and owns its own start-up checks.
func main() {
	slog.SetDefault(newLogger(os.Stdout))
	switch {
	case len(os.Args) >= 2 && os.Args[1] == "api":
		runAPI(os.Args[2:])
	case len(os.Args) >= 2 && os.Args[1] == "worker":
		runWorker(os.Args[2:])
	case len(os.Args) >= 2 && os.Args[1] == "stream":
		runStream(os.Args[2:])
	case len(os.Args) >= 3 && os.Args[1] == "scan" && os.Args[2] == "request":
		runScanRequest(os.Args[3:])
	case len(os.Args) >= 3 && os.Args[1] == "scan" && os.Args[2] == "report":
		runScanReport(os.Args[3:])
	case len(os.Args) >= 3 && os.Args[1] == "scan" && os.Args[2] == "status":
		runScanStatus(os.Args[3:])
	case len(os.Args) >= 2 && os.Args[1] == "account":
		runAccount(os.Args[2:])
	case len(os.Args) >= 2 && os.Args[1] == "playback":
		runPlayback(os.Args[2:])
	case len(os.Args) >= 2 && os.Args[1] == "people":
		runPeople(os.Args[2:])
	case len(os.Args) >= 3 && os.Args[1] == "location" && os.Args[2] == "check":
		runLocationCheck(os.Args[3:])
	case len(os.Args) >= 2 && os.Args[1] == "watch":
		runWatch(os.Args[2:])
	default:
		fmt.Println("Not started: name the role as the first word: api, worker or stream.")
		os.Exit(1)
	}
}

// newLogger writes JSON records to out with their times in UTC.
func newLogger(out io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{ReplaceAttr: utcTimes}))
}

// utcTimes writes log times in UTC, whatever zone the machine is in.
func utcTimes(_ []string, attr slog.Attr) slog.Attr {
	if attr.Value.Kind() == slog.KindTime {
		attr.Value = slog.TimeValue(attr.Value.Time().UTC())
	}
	return attr
}
