package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const addUsage = "usage: because add ID MATCH WHERE CAUSE SINCE UNTIL CHECK SOURCE, or one tab-separated row on stdin"

// runAdd inserts one row above the resolved marker, where it will match. Appending to the end of
// the file with >> puts a row below the marker once one exists, and such a row never matches. The
// row comes as eight arguments (an empty optional field is written as "-") or as one tab-separated
// line on stdin. It is checked with the parser lint uses and refused if its id is already taken.
func runAdd(out io.Writer, args []string, stdin io.Reader) error {
	line, err := addLine(args, stdin)
	if err != nil {
		return err
	}
	row, err := parseRow(line, 1)
	if err != nil {
		why := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(err.Error(), "line 1"), ":"))
		if strings.HasPrefix(why, "(") {
			return fmt.Errorf("row refused %s", why) // "(id): what is wrong"
		}
		return fmt.Errorf("row refused: %s", why)
	}
	p := tablePath()
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	unlock, err := lockTable(p)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	t, err := Parse(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("the table does not parse, so nothing was added: %w", err)
	}
	for _, r := range append(append([]Row{}, t.Active...), t.Resolved...) {
		if r.ID == row.ID {
			return fmt.Errorf("row refused: id %q is already used on line %d", row.ID, r.Line)
		}
	}
	lines, at := insertAboveMarker(t.Lines, line)
	buf := []byte(strings.Join(lines, "\n") + "\n")
	if _, err := Parse(bytes.NewReader(buf)); err != nil {
		return fmt.Errorf("table with the row added would not parse, left unchanged: %w", err)
	}
	if err := writeTable(p, buf); err != nil {
		return err
	}
	fmt.Fprintf(out, "added %s on line %d of %s\n", row.ID, at, p)
	return nil
}

// addLine builds the row's text from eight arguments, or reads exactly one non-blank line from
// stdin when there are none.
func addLine(args []string, stdin io.Reader) (string, error) {
	if len(args) == 0 || (len(args) == 1 && args[0] == "-") {
		var rows []string
		sc := bufio.NewScanner(stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) != "" {
				rows = append(rows, strings.TrimRight(sc.Text(), "\r"))
			}
		}
		if err := sc.Err(); err != nil {
			return "", err
		}
		if len(rows) != 1 {
			return "", fmt.Errorf("want exactly one row on stdin, got %d; %s", len(rows), addUsage)
		}
		if strings.HasPrefix(strings.TrimSpace(rows[0]), "#") {
			return "", fmt.Errorf("row refused: a line starting with # is a comment, not a row")
		}
		return rows[0], nil
	}
	if len(args) != columns {
		return "", fmt.Errorf("want %d arguments, got %d; %s", columns, len(args), addUsage)
	}
	f := make([]string, columns)
	for i, a := range args {
		if strings.ContainsAny(a, "\t\n\r") {
			return "", fmt.Errorf("row refused: argument %d holds a tab or newline, which would split the row", i+1)
		}
		f[i] = strings.TrimSpace(a)
		if f[i] == "" && i >= 5 { // until, check, source
			f[i] = "-"
		}
	}
	if strings.HasPrefix(f[0], "#") {
		return "", fmt.Errorf("row refused: an id starting with # would make the row a comment")
	}
	return strings.Join(f, "\t"), nil
}

// insertAboveMarker puts line right after the last non-blank line before the resolved marker (or
// before the end of the file when there is none), so blank lines separating the marker stay put. It
// returns the new lines and the row's 1-based line number.
func insertAboveMarker(lines []string, line string) ([]string, int) {
	at := len(lines)
	for i, l := range lines {
		if strings.EqualFold(strings.TrimSpace(l), resolvedMarker) {
			at = i
			break
		}
	}
	for at > 0 && strings.TrimSpace(lines[at-1]) == "" {
		at--
	}
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:at]...)
	out = append(out, line)
	out = append(out, lines[at:]...)
	return out, at + 1
}

// lockTable takes an exclusive flock on a sidecar file beside the table, so two writers through
// because never interleave a read and a rewrite. The table itself cannot carry the lock, since the
// rewrite replaces it by rename.
func lockTable(p string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// writeTable replaces the file at p (already resolved through any symlink) with buf by writing a
// temporary file beside it and renaming it into place, keeping the existing file's mode.
func writeTable(p string, buf []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(p); err == nil {
		mode = fi.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), filepath.Base(p)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(buf); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}
