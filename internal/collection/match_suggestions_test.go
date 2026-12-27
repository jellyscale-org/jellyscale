package collection

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testJPEGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 20, G: 40, B: 80, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSplitFilmFileAndFolder(t *testing.T) {
	tests := []struct {
		key        string
		discFolder bool
		wantFile   string
		nilFile    bool
		wantFolder string
		nilFolder  bool
	}{
		{"Quiet Coast (1961)/The.Quiet.Coast.1961.mkv", false, "The.Quiet.Coast.1961.mkv", false, "Quiet Coast (1961)", false},
		{"Archive/Quiet Coast (1961)/movie.mkv", false, "movie.mkv", false, "Quiet Coast (1961)", false},
		{"movie.mkv", false, "movie.mkv", false, "", true},
		{"/Leading/movie.mp4", false, "movie.mp4", false, "Leading", false},
		{`Folder\Sub\movie.mkv`, false, "movie.mkv", false, "Sub", false},
		{"Folder (2001)", true, "", true, "Folder (2001)", false},
		{"Library/Mr. Sample (2009)", false, "", true, "Mr. Sample (2009)", false},
	}
	for _, tc := range tests {
		file, folder := splitFilmFileAndFolder(tc.key, tc.discFolder)
		if tc.nilFile && file != nil {
			t.Errorf("key %q: file = %q, want nil", tc.key, *file)
		}
		if !tc.nilFile && (file == nil || *file != tc.wantFile) {
			t.Errorf("key %q: file = %v, want %q", tc.key, file, tc.wantFile)
		}
		if tc.nilFolder && folder != nil {
			t.Errorf("key %q: folder = %q, want nil", tc.key, *folder)
		}
		if !tc.nilFolder && (folder == nil || *folder != tc.wantFolder) {
			t.Errorf("key %q: folder = %v, want %q", tc.key, folder, tc.wantFolder)
		}
	}
}

func TestShowFolderFromKey(t *testing.T) {
	tests := []struct {
		key  string
		want string
		nil  bool
	}{
		{"The Harbour (2012)/Season 01/S01E01.mkv", "The Harbour (2012)", false},
		{"The Harbour (2012)/S01/S01E01.mkv", "The Harbour (2012)", false},
		{"The Harbour (2012)/s1/ep.mkv", "The Harbour (2012)", false},
		{"The Harbour (2012)/Specials/S00E01.mkv", "The Harbour (2012)", false},
		{"The Harbour (2012)/Extras/feature.mkv", "The Harbour (2012)", false},
		{"The Harbour (2012)/S01E01.mkv", "The Harbour (2012)", false},
		{"S01E01.mkv", "", true},
	}
	for _, tc := range tests {
		folder := showFolderFromKey(tc.key)
		if tc.nil && folder != nil {
			t.Errorf("key %q: folder = %q, want nil", tc.key, *folder)
		}
		if !tc.nil && (folder == nil || *folder != tc.want) {
			t.Errorf("key %q: folder = %v, want %q", tc.key, folder, tc.want)
		}
	}
}

func TestSplitTrailingYear(t *testing.T) {
	cases := []struct {
		input string
		want  string
		year  int
		ok    bool
	}{
		{"Harbour Film 1984", "Harbour Film", 1984, true},
		{"Harbour Film (1984)", "Harbour Film", 1984, true},
		{"Station 2049", "Station", 2049, true},
		{"1984", "", 0, false},
		{"Film 1800", "", 0, false},
		{"Film 2101", "", 0, false},
		{"Quiet Coast", "", 0, false},
	}
	for _, tc := range cases {
		got, year, ok := splitTrailingYear(tc.input)
		if ok != tc.ok || got != tc.want || year != tc.year {
			t.Errorf("splitTrailingYear(%q) = (%q, %d, %v), want (%q, %d, %v)", tc.input, got, year, ok, tc.want, tc.year, tc.ok)
		}
	}
}

func TestValidateMatchQuery(t *testing.T) {
	if q, err := ValidateMatchQuery("", false, 0, false); err != nil || q != "" {
		t.Errorf("omitted query/year = (%q, %v), want (\"\", nil)", q, err)
	}
	if q, err := ValidateMatchQuery("  Quiet Coast  ", true, 1961, true); err != nil || q != "Quiet Coast" {
		t.Errorf("valid query/year = (%q, %v), want (\"Quiet Coast\", nil)", q, err)
	}
	hundredRunes := strings.Repeat("é", 100)
	if q, err := ValidateMatchQuery(hundredRunes, true, 0, false); err != nil || q != hundredRunes {
		t.Errorf("100 Unicode runes should be accepted: err=%v", err)
	}
	badCases := []struct {
		name          string
		query         string
		queryProvided bool
		year          int
		yearProvided  bool
	}{
		{"empty when provided", "", true, 0, false},
		{"whitespace only", "   \t ", true, 0, false},
		{"control char", "Quiet\nCoast", true, 0, false},
		{"invalid utf8", "Quiet\xffCoast", true, 0, false},
		{"too long runes", strings.Repeat("é", 101), true, 0, false},
		{"year too low", "", false, 1869, true},
		{"year too high", "", false, 2101, true},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateMatchQuery(tc.query, tc.queryProvided, tc.year, tc.yearProvided); !errors.Is(err, ErrInvalidMatchRequest) {
				t.Errorf("got err=%v, want ErrInvalidMatchRequest", err)
			}
		})
	}
}

func TestRankMatchCandidatesPrefersBestAndKeepsWrongYear(t *testing.T) {
	results := []searchResult{
		{ID: 1, Title: "The Quiet Coastline", ReleaseDate: "1962-05-01", Popularity: 50},
		{ID: 2, Title: "The Quiet Coast", ReleaseDate: "1961-04-01", Popularity: 20},
		{ID: 3, Title: "The Quiet Coast", ReleaseDate: "2019-09-10", Popularity: 40},
		{ID: 4, Title: "Harbour Mist", OriginalTitle: "The Quiet Coast", ReleaseDate: "1962-01-01", Popularity: 10},
	}
	// File named with wrong year 1962 still offers the exact 1961 title near the top,
	// right behind an exact original-title match of the exact requested year.
	ranked := rankMatchCandidates(results, "The Quiet Coast", "", 0, false, 1962, false)
	if len(ranked) != 4 {
		t.Fatalf("ranked len = %d, want 4", len(ranked))
	}
	if ranked[0].ID != 4 {
		t.Errorf("first candidate = %d, want 4 (exact original title 1962)", ranked[0].ID)
	}
	if ranked[1].ID != 2 {
		t.Errorf("second candidate = %d, want 2 (exact title 1961)", ranked[1].ID)
	}
	if ranked[2].ID != 3 {
		t.Errorf("third candidate = %d, want 3 (exact title 2019)", ranked[2].ID)
	}
	if ranked[3].ID != 1 {
		t.Errorf("fourth candidate = %d, want 1 (partial title 1962)", ranked[3].ID)
	}
	// Exact year 2019 flips 2019 ahead of 1961 while keeping both.
	ranked2019 := rankMatchCandidates(results, "The Quiet Coast", "", 0, false, 2019, false)
	if ranked2019[0].ID != 3 || ranked2019[1].ID != 2 {
		t.Errorf("year 2019 order = [%d, %d], want [3, 2]", ranked2019[0].ID, ranked2019[1].ID)
	}

	// Trailing year in q handles both "Title Year" and a title that literally ends with a year.
	yearResults := []searchResult{
		{ID: 10, Title: "Harbour Mist", ReleaseDate: "2021-01-01", Popularity: 90},
		{ID: 11, Title: "Harbour Mist", ReleaseDate: "1984-01-01", Popularity: 10},
		{ID: 12, Title: "Station 2049", ReleaseDate: "2017-01-01", Popularity: 20},
		{ID: 13, Title: "Station", ReleaseDate: "1982-01-01", Popularity: 80},
	}
	mist := rankMatchCandidates(yearResults[:2], "Harbour Mist 1984", "Harbour Mist", 1984, true, 1984, false)
	if mist[0].ID != 11 {
		t.Errorf("trailing year order = %d first, want 11 (1984)", mist[0].ID)
	}
	sequel := rankMatchCandidates(yearResults[2:], "Station 2049", "Station", 2049, true, 2049, false)
	if sequel[0].ID != 12 {
		t.Errorf("numeric title order = %d first, want 12 (Station 2049)", sequel[0].ID)
	}
}

func TestPosterTokenSecurity(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	svc := &MatchService{
		Key:            "test-key",
		SealKey:        []byte("01234567890123456789012345678901"),
		Now:            func() time.Time { return now },
		PosterTokenTTL: 24 * time.Hour,
	}
	svc.prepare()

	token := svc.signPosterToken("/AbC_123-xyz.jpg")
	if token == "" {
		t.Fatal("expected signed token")
	}
	path, ok := svc.verifyPosterToken(token, now)
	if !ok || path != "/AbC_123-xyz.jpg" {
		t.Fatalf("verify valid token = (%q, %v), want (/AbC_123-xyz.jpg, true)", path, ok)
	}

	// Expired at exact boundary.
	if _, ok := svc.verifyPosterToken(token, now.Add(24*time.Hour)); ok {
		t.Error("expired token was accepted")
	}

	// Tampered token.
	raw, _ := base64.RawURLEncoding.DecodeString(token)
	raw[len(raw)-1] ^= 0xff
	tampered := base64.RawURLEncoding.EncodeToString(raw)
	if _, ok := svc.verifyPosterToken(tampered, now); ok {
		t.Error("tampered token was accepted")
	}

	// Invalid key / different seal key.
	other := &MatchService{
		Key:     "test-key",
		SealKey: []byte("99999999999999999999999999999999"),
		Now:     func() time.Time { return now },
	}
	other.prepare()
	if _, ok := other.verifyPosterToken(token, now); ok {
		t.Error("token signed with different key was accepted")
	}

	// Empty seal key refuses signing and verifying.
	unkeyed := &MatchService{Key: "test-key", Now: func() time.Time { return now }}
	unkeyed.prepare()
	if got := unkeyed.signPosterToken("/abc.jpg"); got != "" {
		t.Errorf("unkeyed service issued token %q", got)
	}
	if _, ok := unkeyed.verifyPosterToken(token, now); ok {
		t.Error("unkeyed service accepted token")
	}

	// Disallowed paths are never signed.
	for _, bad := range []string{
		"",
		"abc.jpg",
		"/../secret.jpg",
		"/sub/abc.jpg",
		"/abc.jpg?api_key=1",
		"/abc.jpg#frag",
		"/abc.svg",
		"/abc.html",
		"//" + "evil.test/a.jpg",
		"/" + strings.Repeat("a", 129) + ".jpg",
	} {
		if got := svc.signPosterToken(bad); got != "" {
			t.Errorf("signPosterToken(%q) = %q, want empty", bad, got)
		}
	}

	// Forged token with lifetime over 150 days is refused even with valid MAC.
	signCustom := func(posterPath string, exp time.Time) string {
		payload := make([]byte, 1+8+1+len(posterPath))
		payload[0] = matchPosterVersion
		binary.BigEndian.PutUint64(payload[1:9], uint64(exp.Unix()))
		payload[9] = byte(len(posterPath))
		copy(payload[10:], posterPath)
		mac := hmac.New(sha256.New, svc.posterKey)
		_, _ = mac.Write(payload)
		return base64.RawURLEncoding.EncodeToString(append(payload, mac.Sum(nil)...))
	}
	tooLong := signCustom("/ok.jpg", now.Add((ProviderPictureDays+1)*24*time.Hour))
	if _, ok := svc.verifyPosterToken(tooLong, now); ok {
		t.Error("token exceeding provider retention limit was accepted")
	}
	traversal := signCustom("/../etc.jpg", now.Add(time.Hour))
	if _, ok := svc.verifyPosterToken(traversal, now); ok {
		t.Error("signed traversal path was accepted")
	}
}

func TestPosterFetchHardening(t *testing.T) {
	jpegData := testJPEGBytes(t)
	pngData := testPNGBytes(t)
	var sawAuth, sawAPIKey bool

	var upstreamURL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sawAuth = true
		}
		if r.URL.Query().Get("api_key") != "" {
			sawAPIKey = true
		}
		switch r.URL.Path {
		case "/t/p/w500/lying.jpg":
			// Server lies about Content-Type; Jellyscale must sniff real image format.
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write(jpegData)
		case "/t/p/w500/valid.png":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(pngData)
		case "/t/p/w500/html.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("<html><script>alert(1)</script></html>"))
		case "/t/p/w500/redirect.jpg":
			http.Redirect(w, r, upstreamURL+"/t/p/w500/valid.png", http.StatusFound)
		case "/t/p/w500/huge.jpg":
			_, _ = w.Write(make([]byte, matchPosterLimit+1))
		case "/t/p/w500/gone.jpg":
			w.WriteHeader(http.StatusNotFound)
		case "/t/p/w500/down.jpg":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	upstreamURL = upstream.URL

	svc := &MatchService{
		Key:            "eyJhbGciOiJIUzI1NiJ9.payload.sig",
		SealKey:        []byte("01234567890123456789012345678901"),
		ImageBase:      upstream.URL + "/t/p/w500",
		RequestTimeout: 2 * time.Second,
	}
	svc.prepare()

	poster, err := svc.Poster(context.Background(), svc.signPosterToken("/lying.jpg"))
	if err != nil {
		t.Fatalf("lying.jpg: unexpected error: %v", err)
	}
	if poster.ContentType != "image/jpeg" || !bytes.Equal(poster.Data, jpegData) {
		t.Errorf("lying.jpg: got %q (%d bytes), want image/jpeg", poster.ContentType, len(poster.Data))
	}
	if sawAuth || sawAPIKey {
		t.Error("image CDN request leaked API credential")
	}

	pngPoster, err := svc.Poster(context.Background(), svc.signPosterToken("/valid.png"))
	if err != nil || pngPoster.ContentType != "image/png" {
		t.Errorf("valid.png: got (%q, %v), want image/png", pngPoster.ContentType, err)
	}

	for _, tc := range []struct {
		name string
		path string
		want error
	}{
		{"html payload", "/html.jpg", ErrMetadataProviderUnavailable},
		{"redirect refused", "/redirect.jpg", ErrMetadataProviderUnavailable},
		{"oversized body", "/huge.jpg", ErrMetadataProviderUnavailable},
		{"upstream 404", "/gone.jpg", ErrNoMatchPoster},
		{"upstream 500", "/down.jpg", ErrMetadataProviderUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Poster(context.Background(), svc.signPosterToken(tc.path))
			if !errors.Is(err, tc.want) {
				t.Errorf("%s: got err=%v, want %v", tc.name, err, tc.want)
			}
		})
	}

	// Missing API key refuses cleanly.
	noKey := &MatchService{SealKey: svc.SealKey, ImageBase: svc.ImageBase}
	noKey.prepare()
	if _, err := noKey.Poster(context.Background(), svc.signPosterToken("/valid.png")); !errors.Is(err, ErrMetadataProviderNotConfigured) {
		t.Errorf("missing key: got err=%v, want ErrMetadataProviderNotConfigured", err)
	}

	// Saturated poster gate returns ErrMatchBusy immediately.
	busy := &MatchService{Key: "k", SealKey: svc.SealKey, ImageBase: svc.ImageBase, MaxPosterConns: 1}
	busy.prepare()
	busy.posterGate <- struct{}{}
	if _, err := busy.Poster(context.Background(), svc.signPosterToken("/valid.png")); !errors.Is(err, ErrMatchBusy) {
		t.Errorf("busy gate: got err=%v, want ErrMatchBusy", err)
	}
	<-busy.posterGate
}
