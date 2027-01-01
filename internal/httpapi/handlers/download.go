// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"io"
	"log/slog"
	"net/http"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
)

// streamDownload sends a file that is produced while it is sent.
//
// A failure before the first byte is an ordinary problem response. After it,
// the status has gone out as 200 and nothing written now can take that back:
// appending a problem document only puts JSON on the end of a database file,
// and returning ends the response cleanly, so the client keeps a short file and
// calls it done. The connection is torn down instead, which every client
// reports as a failed download.
func streamDownload(
	w http.ResponseWriter, r *http.Request, d httpapi.Deps,
	write func(io.Writer) error,
	fail func(error),
) {
	sent := &countingWriter{w: w}
	err := write(sent)
	switch {
	case err == nil:
	case sent.n == 0:
		w.Header().Del("Content-Disposition")
		w.Header().Del("Content-Length")
		fail(err)
	default:
		if d.Logger != nil {
			d.Logger.ErrorContext(r.Context(), "download broke off",
				slog.String("path", r.URL.Path), slog.Int64("bytes_sent", sent.n), slog.Any("error", err))
		}
		panic(http.ErrAbortHandler)
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}
