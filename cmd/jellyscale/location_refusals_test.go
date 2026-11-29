package main_test

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A started role checks the shape of each location setting before it does
// anything else. A bad value is named by its setting and line, and never printed.
func TestAStartedServerRefusesLocationSettingsNamingTheRuleNotTheValue(t *testing.T) {
	rows := []struct {
		name   string
		extra  []string
		bad    int // The 0-based index in extra of the line the message names.
		want   string
		hidden string // A value that must not be printed.
	}{
		{
			name:  "a path that is not absolute",
			extra: diskLines("films", "films"),
			bad:   1,
			want:  "Not started: setting location.films.path at line {line} of {file} must be an absolute path with no empty, . or .. part and no trailing /.",
		},
		{
			name: "an endpoint that carries a password",
			extra: []string{
				"location.made.kind = s3",
				"location.made.endpoint = https://user:hunter2@objects.example.com:3900",
				"location.made.bucket = made-bucket",
				"location.made.region = garage",
			},
			bad:    1,
			want:   "Not started: setting location.made.endpoint at line {line} of {file} must be https:// or http://, a host and an optional port, and nothing else. Credentials go in the environment; the value is not shown.",
			hidden: "hunter2",
		},
		{
			name: "a bucket name with capitals",
			extra: []string{
				"location.made.kind = s3",
				"location.made.endpoint = http://127.0.0.1:9000",
				"location.made.bucket = Made_Bucket",
				"location.made.region = garage",
			},
			bad:  2,
			want: "Not started: setting location.made.bucket at line {line} of {file} must be 3 to 63 lowercase letters, digits, - or ., starting and ending with a letter or digit.",
		},
		{
			name: "a key that the other kind of location does not take",
			extra: []string{
				"location.films.kind = disk",
				"location.films.path = /srv/films",
				"location.films.bucket = films-bucket",
			},
			bad:  2,
			want: "Not started: setting location.films.bucket at line {line} of {file} does not apply to a disk location.",
		},
		{
			name:  "a location name of 17 characters",
			extra: diskLines("abcdefghijklmnopq", "/srv/films"),
			bad:   0,
			want:  "Not started: line {line} of {file} names a location with other than 1 to 16 lowercase letters and digits, starting with a letter.",
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			path := servertest.ConfigFile(t, append(baseLines(), row.extra...))
			line := len(baseLines()) + row.bad + 1
			want := strings.NewReplacer("{file}", path, "{line}", strconv.Itoa(line)).Replace(row.want)
			code, out := runJellyscale(t, locationEnv(), "api", "--config", path)
			if code == 0 {
				t.Errorf("the server started with this setting:\n%s", out)
			}
			if !strings.Contains(out, want) {
				t.Errorf("the refusal does not name the rule:\nwant: %s\ngot:\n%s", want, out)
			}
			if row.hidden != "" && strings.Contains(out, row.hidden) {
				t.Errorf("the refusal printed %q:\n%s", row.hidden, out)
			}
		})
	}
}

// A location check runs every start check: locations that can't be read
// unambiguously, or whose credentials are missing, are refused with the rule
// they break, and no store is asked anything.
func TestALocationCheckRefusesWhatNoLocationCanAnswerFor(t *testing.T) {
	base := t.TempDir()
	other := t.TempDir()
	objects, carried := fakeObjectStore(t, false)
	overlapping := []string{
		"location.films.kind = disk",
		"location.films.path = " + base,
		"location.made.kind = disk",
		"location.made.path = " + filepath.Join(base, "made"),
		"made.location = made",
	}
	undeclared := []string{
		"location.films.kind = disk",
		"location.films.path = " + base,
		"location.made.kind = disk",
		"location.made.path = " + other,
		"made.location = archive",
	}
	noFilms := []string{
		"location.made.kind = disk",
		"location.made.path = " + other,
		"made.location = made",
	}
	missingPair := append(s3Lines("films", objects), "location.made.kind = disk", "location.made.path = "+other, "made.location = made")
	rows := []struct {
		name  string
		lines []string
		env   []string
		want  []string
	}{
		{
			name:  "two folders, one inside the other",
			lines: overlapping,
			want:  []string{"Not started: location films and location made overlap. Give each its own folder or bucket."},
		},
		{
			name:  "a made location that names no declared location",
			lines: undeclared,
			want:  []string{"Not started: setting made.location at line {line} of {file} must name a declared location."},
		},
		{
			name:  "no location for films",
			lines: noFilms,
			want:  []string{"Not started: declare a location for films, other than the one made.location names."},
		},
		{
			name:  "a films location with no credentials in the environment, though AWS variables are set",
			lines: missingPair,
			env: []string{
				"AWS_ACCESS_KEY_ID=AWSDECOYKEY",
				"AWS_SECRET_ACCESS_KEY=awsdecoysecret",
				"AWS_SHARED_CREDENTIALS_FILE=" + servertest.ConfigFile(t, []string{"[default]", "aws_access_key_id = SHAREDDECOYKEY"}),
			},
			want: []string{
				"Not started: environment variable JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID is not set; location films needs it.",
				"Not started: environment variable JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY is not set; location films needs it.",
			},
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			before := carried.text()
			path := servertest.ConfigFile(t, append(baseLines(), row.lines...))
			code, out := runJellyscale(t, locationEnv(row.env...), "location", "check", "--config", path)
			if code == 0 {
				t.Errorf("the check passed:\n%s", out)
			}
			for _, want := range row.want {
				want = strings.NewReplacer("{file}", path, "{line}", fmt.Sprint(len(baseLines())+5)).Replace(want)
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in:\n%s", want, out)
				}
			}
			if carried.text() != before {
				t.Errorf("a store was asked something the refusal should have stopped")
			}
		})
	}
}
