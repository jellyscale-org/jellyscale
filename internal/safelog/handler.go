package safelog

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

const maxDistinctDetails = 5

// Handler builds jellyscale's JSON slog handler: UTC timestamps, detailed
// causes stripped unless detailed is true, and a guard that replaces any error
// attribute with Cause and any other free-form value with its Go type name.
func Handler(w io.Writer, detailed bool) slog.Handler {
	return slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: ReplaceAttr(detailed)})
}

// ReplaceAttr enforces UTC timestamps, the logs.detailed switch and the final
// safety guard on every log attribute before it is written.
func ReplaceAttr(detailed bool) func([]string, slog.Attr) slog.Attr {
	return func(groups []string, attr slog.Attr) slog.Attr {
		if len(groups) == 0 && attr.Key == "detail" {
			if !detailed {
				return slog.Attr{}
			}
			if attr.Value.Kind() == slog.KindString && attr.Value.String() == "" {
				return slog.Attr{}
			}
		}
		val := attr.Value.Resolve()
		switch val.Kind() {
		case slog.KindTime:
			attr.Value = slog.TimeValue(val.Time().UTC())
		case slog.KindAny:
			raw := val.Any()
			if raw == nil {
				return attr
			}
			if _, ok := raw.(slog.Level); ok {
				return attr
			}
			if err, ok := raw.(error); ok {
				attr.Value = slog.StringValue(Cause(err))
			} else {
				attr.Value = slog.StringValue(TypeName(raw))
			}
		}
		return attr
	}
}

// HTTPServerError maps a raw net/http Server.ErrorLog line to a fixed safe
// phrase, never echoing client addresses, request text or panic values.
func HTTPServerError(line []byte) string {
	trimmed := bytes.TrimSpace(line)
	switch {
	case bytes.HasPrefix(trimmed, []byte("http: TLS handshake error")):
		return "TLS handshake error"
	case bytes.HasPrefix(trimmed, []byte("http: Accept error:")):
		if bytes.Contains(trimmed, []byte("too many open files")) {
			return "accept error: EMFILE"
		}
		return "accept error"
	case bytes.HasPrefix(trimmed, []byte("http: superfluous response.WriteHeader")):
		return "superfluous WriteHeader call"
	case bytes.HasPrefix(trimmed, []byte("http: multiple response.WriteHeader")):
		return "multiple WriteHeader calls"
	case bytes.HasPrefix(trimmed, []byte("http: panic serving")):
		return "handler panic"
	case bytes.HasPrefix(trimmed, []byte("http: URL query contains semicolon")):
		return "URL query contains semicolon"
	case bytes.HasPrefix(trimmed, []byte("http: ContentLength=")),
		bytes.HasPrefix(trimmed, []byte("http: wrote more than the declared Content-Length")):
		return "response exceeded Content-Length"
	case bytes.HasPrefix(trimmed, []byte("http: invalid ")):
		return "invalid HTTP operation"
	default:
		return "unclassified net/http error"
	}
}

// DetailList collects distinct safe causes for a counted minute window, keeping
// up to 5 and counting the rest as "and N more".
type DetailList struct {
	items []string
	seen  map[string]struct{}
	extra int
}

// Add records one safe cause string. Empty strings are ignored.
func (list *DetailList) Add(detail string) {
	if detail == "" {
		return
	}
	if list.seen == nil {
		list.seen = map[string]struct{}{}
	}
	if _, exists := list.seen[detail]; exists {
		return
	}
	list.seen[detail] = struct{}{}
	if len(list.items) < maxDistinctDetails {
		list.items = append(list.items, detail)
		return
	}
	list.extra++
}

// Format joins the recorded distinct causes, appending "; and N more" when more
// than 5 distinct causes were seen.
func (list *DetailList) Format() string {
	if len(list.items) == 0 {
		return ""
	}
	joined := strings.Join(list.items, "; ")
	if list.extra > 0 {
		return fmt.Sprintf("%s; and %d more", joined, list.extra)
	}
	return joined
}
