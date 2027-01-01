// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func attempts(t *testing.T, l *Logger, n int) {
	t.Helper()
	for range n {
		if _, err := l.Attempt(context.Background(), Record{Actor: "operator", Action: "auth.logout"}); err != nil {
			t.Fatalf("attempt: %v", err)
		}
	}
}

// A power loss or a full disk leaves half a line at the end of the day's file.
// The daemon has to start, keep the bytes, and say that the chain has a gap.
func TestAHalfWrittenLastLineIsSetAsideAndReported(t *testing.T) {
	const fragment = `{"seq":3,"ts":"2027-01-01T00:00:00Z","actor":"opera`

	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	attempts(t, l, 2)
	path := l.CurrentFile()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, filePerm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(fragment); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	l, err = Open(dir)
	if err != nil {
		t.Fatalf("the log did not open: %v", err)
	}
	defer l.Close()
	attempts(t, l, 1)

	ok, file, line, err := l.Verify(context.Background())
	if err != nil || ok || file != path || line != 3 {
		t.Errorf("verify = ok %v, %s line %d, err %v; want a finding at %s line 3", ok, file, line, err, path)
	}
	page, err := l.Query(context.Background(), Filter{})
	if err != nil || len(page.Items) != 3 {
		t.Fatalf("query: %d records, %v; want 3", len(page.Items), err)
	}
	kept, _ := filepath.Glob(path + ".torn-*")
	if len(kept) != 1 {
		t.Fatalf("set aside: %v", kept)
	}
	if got, err := os.ReadFile(kept[0]); err != nil || string(got) != fragment {
		t.Errorf("set aside %q, %v", got, err)
	}
}

// A whole record that only lost its line break is a record.
func TestALastLineMissingOnlyItsBreakIsKept(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	attempts(t, l, 2)
	path := l.CurrentFile()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.TrimSuffix(string(data), "\n")), filePerm); err != nil {
		t.Fatal(err)
	}

	l, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	attempts(t, l, 1)
	if ok, file, line, err := l.Verify(context.Background()); err != nil || !ok {
		t.Fatalf("verify = ok %v, %s line %d, err %v", ok, file, line, err)
	}
}

// A write that fails part way, with the process still running, must not leave
// its half for the next record to be written after.
func TestAFailedWriteLeavesNothingBehind(t *testing.T) {
	dir := t.TempDir()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	attempts(t, l, 1)

	l.write = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, errors.New("no space left on device")
	}
	if _, err := l.Attempt(context.Background(), Record{Action: "auth.logout"}); err == nil {
		t.Fatal("the failed write was not reported")
	}
	l.write = (*os.File).Write
	attempts(t, l, 1)

	if ok, file, line, err := l.Verify(context.Background()); err != nil || !ok {
		t.Fatalf("verify = ok %v, %s line %d, err %v", ok, file, line, err)
	}
}
