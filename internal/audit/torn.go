// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// tornSuffix names the file a half-written line is moved to:
// audit-<day>.jsonl.torn-<line>. It matches neither suffix the readers look for.
const tornSuffix = ".torn-"

// setAsideTornLine deals with a last line that was never finished: a power
// loss, or a disk that filled up. Such a line cannot be decoded, and refusing
// to start over it took the whole product down.
//
// Only a line without its line break is touched, which is what an interrupted
// write leaves. A whole record that lost just the break gets it back. Anything
// else is moved, byte for byte, into a file beside the day's, and verification
// reports it. Every complete line stays where it is.
func setAsideTornLine(dir string) error {
	files, err := allFiles(dir)
	if err != nil {
		return err
	}
	for i := len(files) - 1; i >= 0; i-- {
		path := files[i]
		if strings.HasSuffix(path, compressedExt) {
			// Compressed by a process that was running well after the write.
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // audit owns its own log directory
		if err != nil {
			return err
		}
		if len(data) == 0 {
			continue
		}
		if data[len(data)-1] == '\n' {
			return nil
		}
		start := bytes.LastIndexByte(data, '\n') + 1
		if rec, err := decodeLine(data[start:]); err == nil && rec.Hash != "" {
			return appendSynced(path, []byte("\n"))
		}

		at := bytes.Count(data[:start], []byte("\n")) + 1
		aside := path + tornSuffix + strconv.Itoa(at)
		if err := appendSynced(aside, data[start:]); err != nil {
			return err
		}
		if err := syncDir(dir); err != nil {
			return err
		}
		// The copy is durable, so the line can go.
		if err := os.Truncate(path, int64(start)); err != nil {
			return err
		}
		slog.Error("audit: the last line of the log was never finished; it was set aside",
			slog.String("file", filepath.Base(path)), slog.Int("line", at),
			slog.String("set_aside", filepath.Base(aside)))
		if start > 0 {
			return nil
		}
	}
	return nil
}

func appendSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerm) //nolint:gosec // audit owns its own log directory
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// tornAt answers the line at which something was set aside from the day file at
// path, compressed since or not, and 0 when nothing was.
func tornAt(path string) (int, error) {
	kept, err := filepath.Glob(strings.TrimSuffix(path, compressedExt) + tornSuffix + "*")
	if err != nil {
		return 0, fmt.Errorf("audit: look for set-aside lines: %w", err)
	}
	first := 0
	for _, name := range kept {
		at, err := strconv.Atoi(name[strings.LastIndex(name, "-")+1:])
		if err == nil && (first == 0 || at < first) {
			first = at
		}
	}
	return first, nil
}
