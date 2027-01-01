package watch

import (
	"slices"
	"strings"
	"testing"
)

func TestMountsBelow(t *testing.T) {
	// The layout of /proc/self/mountinfo: the mount point is the fifth field,
	// with spaces and backslashes written in octal.
	table := `21 1 254:0 / / rw,relatime shared:1 - ext4 /dev/root rw
40 21 0:35 / /films rw,relatime - overlay overlay rw
41 40 0:41 /a /films/movies rw,relatime - cifs //server/share rw
42 40 0:42 /b /films/tv\040shows rw,relatime shared:2 master:3 - cifs //server/share rw
43 21 0:43 / /films-other rw,relatime - nfs4 server:/other rw
44 41 0:44 / /films/movies/uhd\134old rw - nfs4 server:/uhd rw
`
	got, err := mountsBelow(strings.NewReader(table), "/films")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/films/movies", "/films/tv shows", `/films/movies/uhd\old`}
	if !slices.Equal(got, want) {
		t.Fatalf("mounts below = %q, want %q", got, want)
	}
	if got, _ := mountsBelow(strings.NewReader(table), "/"); len(got) != 5 {
		t.Fatalf("mounts below / = %q, want every mount but / itself", got)
	}
}
