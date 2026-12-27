package collection

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	matchPosterVersion byte  = 1
	matchPosterLimit   int64 = 5 << 20
	maxPosterTokenLen        = 256
)

// matchPosterPathRe allows only a single flat TMDB image file name: no
// traversal, no nested slashes, no query strings, and only image extensions.
var matchPosterPathRe = regexp.MustCompile(`^/[A-Za-z0-9_-]{1,128}\.(jpg|jpeg|png|webp)$`)

var matchPosterTypes = map[string]string{
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
}

// MatchPoster is a validated poster image fetched from the metadata provider.
type MatchPoster struct {
	Data        []byte
	ContentType string
}

func (service *MatchService) signPosterToken(posterPath string) string {
	if len(service.posterKey) == 0 || !matchPosterPathRe.MatchString(posterPath) {
		return ""
	}
	expiresAt := service.Now().Add(service.PosterTokenTTL).Unix()
	payload := make([]byte, 1+8+1+len(posterPath))
	payload[0] = matchPosterVersion
	binary.BigEndian.PutUint64(payload[1:9], uint64(expiresAt))
	payload[9] = byte(len(posterPath))
	copy(payload[10:], posterPath)

	mac := hmac.New(sha256.New, service.posterKey)
	_, _ = mac.Write(payload)
	token := append(payload, mac.Sum(nil)...)
	return base64.RawURLEncoding.EncodeToString(token)
}

func (service *MatchService) verifyPosterToken(token string, now time.Time) (string, bool) {
	if len(service.posterKey) == 0 || token == "" || len(token) > maxPosterTokenLen {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != token {
		return "", false
	}
	if len(raw) < 1+8+1+1+sha256.Size {
		return "", false
	}
	payload := raw[:len(raw)-sha256.Size]
	tag := raw[len(raw)-sha256.Size:]
	mac := hmac.New(sha256.New, service.posterKey)
	_, _ = mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil), tag) {
		return "", false
	}
	if payload[0] != matchPosterVersion {
		return "", false
	}
	expiresAt := int64(binary.BigEndian.Uint64(payload[1:9]))
	nowUnix := now.Unix()
	maxUnix := nowUnix + int64(maxMatchPosterTTL/time.Second)
	if expiresAt <= nowUnix || expiresAt > maxUnix {
		return "", false
	}
	pathLen := int(payload[9])
	if pathLen == 0 || 10+pathLen != len(payload) {
		return "", false
	}
	posterPath := string(payload[10:])
	if !matchPosterPathRe.MatchString(posterPath) {
		return "", false
	}
	return posterPath, true
}

func (service *MatchService) posterTargetURL(posterPath string) (string, bool) {
	if !matchPosterPathRe.MatchString(posterPath) {
		return "", false
	}
	baseRaw := strings.TrimRight(service.ImageBase, "/")
	base, err := url.Parse(baseRaw)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return "", false
	}
	target := baseRaw + posterPath
	parsed, err := url.Parse(target)
	if err != nil {
		return "", false
	}
	prefix := base.Path + "/"
	if parsed.Scheme != base.Scheme || parsed.Host != base.Host || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || !strings.HasPrefix(parsed.Path, prefix) {
		return "", false
	}
	return parsed.String(), true
}

// Poster verifies a server-issued suggestion poster token and fetches the image
// strictly from the configured metadata image base without sending credentials
// or following redirects.
func (service *MatchService) Poster(ctx context.Context, token string) (MatchPoster, error) {
	service.prepare()
	if strings.TrimSpace(service.Key) == "" {
		return MatchPoster{}, ErrMetadataProviderNotConfigured
	}
	posterPath, ok := service.verifyPosterToken(token, service.Now())
	if !ok {
		return MatchPoster{}, ErrNoMatchPoster
	}
	targetURL, ok := service.posterTargetURL(posterPath)
	if !ok {
		return MatchPoster{}, ErrNoMatchPoster
	}
	release, ok := tryTake(service.posterGate)
	if !ok {
		return MatchPoster{}, ErrMatchBusy
	}
	defer release()

	requestCtx, cancel := context.WithTimeout(ctx, service.RequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return MatchPoster{}, ErrNoMatchPoster
	}
	// Image CDN never receives any credential or API key.
	response, err := service.client.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return MatchPoster{}, ctx.Err()
		}
		service.Log.Warn("metadata suggestion poster unavailable", "reason", failureUnreachable)
		return MatchPoster{}, ErrMetadataProviderUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return MatchPoster{}, ErrNoMatchPoster
	}
	if response.StatusCode != http.StatusOK {
		service.Log.Warn("metadata suggestion poster unavailable", "reason", failureProvider)
		return MatchPoster{}, ErrMetadataProviderUnavailable
	}
	data, err := service.client.read(ctx, response.Body, matchPosterLimit, requestCtx)
	if err != nil {
		if ctx.Err() != nil {
			return MatchPoster{}, ctx.Err()
		}
		service.Log.Warn("metadata suggestion poster unavailable", "reason", err.Error())
		return MatchPoster{}, ErrMetadataProviderUnavailable
	}
	extension, _, _, ok := imageFormat(data)
	if !ok {
		service.Log.Warn("metadata suggestion poster unavailable", "reason", failureBadResponse)
		return MatchPoster{}, ErrMetadataProviderUnavailable
	}
	contentType, ok := matchPosterTypes[extension]
	if !ok {
		return MatchPoster{}, ErrMetadataProviderUnavailable
	}
	return MatchPoster{Data: data, ContentType: contentType}, nil
}

// ValidatePosterToken exposes token verification for callers that only need to
// check whether an opaque token is authentic without making a network request.
func (service *MatchService) ValidatePosterToken(token string) bool {
	service.prepare()
	_, ok := service.verifyPosterToken(token, service.Now())
	return ok
}
