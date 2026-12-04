// Package safelog turns failures and crashes into log fields that never carry
// configured credentials, strip detailed error text when detailed logs are off,
// and keep stack traces to base file names.
package safelog

import (
	"cmp"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/oauth2"
)

const (
	maxDistinctDetails = 5
	maxErrorNodes      = 64
	secretPlaceholder  = "[secret]"
)

var oauthCodePattern = regexp.MustCompile(`^[a-z_]{1,64}$`)

// Detail returns err.Error() with every *oauth2.RetrieveError inside replaced
// by "oauth2: HTTP <StatusCode> <ErrorCode>" (including ErrorCode only when it
// matches ^[a-z_]{1,64}$), so token endpoint response bodies and descriptions
// never reach a log line.
func Detail(err error) string {
	if err == nil {
		return ""
	}
	if retrieveErr, ok := err.(*oauth2.RetrieveError); ok {
		return formatRetrieveError(retrieveErr)
	}
	found := collectRetrieveErrors(err)
	text := err.Error()
	if len(found) == 0 {
		return text
	}
	type replacement struct {
		original string
		scrubbed string
	}
	pairs := make([]replacement, 0, len(found))
	for _, retrieveErr := range found {
		if retrieveErr.ErrorCode == "" && retrieveErr.Response == nil {
			continue
		}
		pairs = append(pairs, replacement{
			original: retrieveErr.Error(),
			scrubbed: formatRetrieveError(retrieveErr),
		})
	}
	// Replace longer matches first so one error string cannot partially mask another.
	slices.SortFunc(pairs, func(first, second replacement) int {
		return cmp.Compare(len(second.original), len(first.original))
	})
	for _, pair := range pairs {
		if pair.original != "" {
			text = strings.ReplaceAll(text, pair.original, pair.scrubbed)
		}
	}
	return text
}

func formatRetrieveError(retrieveErr *oauth2.RetrieveError) string {
	statusCode := 0
	if retrieveErr.Response != nil {
		statusCode = retrieveErr.Response.StatusCode
	}
	if oauthCodePattern.MatchString(retrieveErr.ErrorCode) {
		return fmt.Sprintf("oauth2: HTTP %d %s", statusCode, retrieveErr.ErrorCode)
	}
	return fmt.Sprintf("oauth2: HTTP %d", statusCode)
}

func collectRetrieveErrors(root error) []*oauth2.RetrieveError {
	var found []*oauth2.RetrieveError
	stack := []error{root}
	for visited := 0; len(stack) > 0 && visited < maxErrorNodes; visited++ {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if current == nil {
			continue
		}
		if retrieveErr, ok := current.(*oauth2.RetrieveError); ok {
			found = append(found, retrieveErr)
		}
		if multi, ok := current.(interface{ Unwrap() []error }); ok {
			children := multi.Unwrap()
			for index := len(children) - 1; index >= 0; index-- {
				stack = append(stack, children[index])
			}
			continue
		}
		if single, ok := current.(interface{ Unwrap() error }); ok {
			stack = append(stack, single.Unwrap())
		}
	}
	return found
}

// Handler builds jellyscale's JSON slog handler: UTC timestamps, every
// configured secret replaced with "[secret]" in every string attribute and in
// msg whether detailed is on or off, top-level detail removed when detailed is
// off or empty, and a backstop converting error and free-form attributes.
func Handler(output io.Writer, detailed bool, secrets ...string) slog.Handler {
	replacer := secretReplacer(secrets)
	return slog.NewJSONHandler(output, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			return replaceAttr(groups, attr, detailed, replacer)
		},
	})
}

func secretReplacer(secrets []string) *strings.Replacer {
	filtered := make([]string, 0, len(secrets))
	for _, secret := range secrets {
		if secret != "" {
			filtered = append(filtered, secret)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	slices.SortFunc(filtered, func(first, second string) int {
		if byLen := cmp.Compare(len(second), len(first)); byLen != 0 {
			return byLen
		}
		return cmp.Compare(first, second)
	})
	filtered = slices.Compact(filtered)
	pairs := make([]string, 0, len(filtered)*2)
	for _, secret := range filtered {
		pairs = append(pairs, secret, secretPlaceholder)
	}
	return strings.NewReplacer(pairs...)
}

func redact(text string, replacer *strings.Replacer) string {
	if replacer == nil || text == "" {
		return text
	}
	return replacer.Replace(text)
}

func replaceAttr(groups []string, attr slog.Attr, detailed bool, replacer *strings.Replacer) slog.Attr {
	if len(groups) == 0 && attr.Key == "detail" {
		if !detailed {
			return slog.Attr{}
		}
		if attr.Value.Kind() == slog.KindString && attr.Value.String() == "" {
			return slog.Attr{}
		}
	}
	resolved := attr.Value.Resolve()
	switch resolved.Kind() {
	case slog.KindTime:
		attr.Value = slog.TimeValue(resolved.Time().UTC())
	case slog.KindString:
		attr.Value = slog.StringValue(redact(resolved.String(), replacer))
	case slog.KindAny:
		raw := resolved.Any()
		if raw == nil {
			return attr
		}
		if _, isLevel := raw.(slog.Level); isLevel {
			return attr
		}
		attr.Value = slog.StringValue(formatAnyAttr(raw, detailed, replacer))
	}
	return attr
}

func formatAnyAttr(raw any, detailed bool, replacer *strings.Replacer) string {
	if !detailed {
		return TypeName(raw)
	}
	if err, ok := raw.(error); ok {
		return redact(Detail(err), replacer)
	}
	return redact(fmt.Sprint(raw), replacer)
}

// DetailList collects distinct details for a counted minute window, keeping up
// to 5 and counting the rest as "and N more".
type DetailList struct {
	items []string
	seen  map[string]struct{}
	extra int
}

// Add records one detail string. Empty strings are ignored.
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

// Format joins the recorded distinct details, appending "; and N more" when more
// than 5 distinct details were seen.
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
