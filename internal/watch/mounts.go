package watch

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// MountsBelow lists the mount points under dir, as Linux's mount table has them.
func MountsBelow(dir string) ([]string, error) {
	table, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer table.Close()
	// The table names real folders, so a dir reached through a link is resolved.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return mountsBelow(table, dir)
}

// mountPointEscapes undoes the octal the mount table writes in a mount point.
var mountPointEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func mountsBelow(table io.Reader, dir string) ([]string, error) {
	below := strings.TrimSuffix(filepath.Clean(dir), "/") + "/"
	var found []string
	lines := bufio.NewScanner(table)
	lines.Buffer(nil, 1<<20) // An overlay lists every layer on its line.
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 5 {
			continue
		}
		if point := mountPointEscapes.Replace(fields[4]); point != below && strings.HasPrefix(point, below) {
			found = append(found, point)
		}
	}
	return found, lines.Err()
}
