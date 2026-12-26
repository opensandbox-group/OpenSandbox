// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alibaba/opensandbox/execd/pkg/web/model"
)

// errRangeUnsatisfiable reports a well-formed header that selects no byte of
// the content. Callers answer it with 416 and the unsatisfied-range
// Content-Range that RFC 7233 section 4.4 asks for.
var errRangeUnsatisfiable = errors.New("invalid range: no byte selected")

type httpRange struct {
	start, length int64
}

// rangeSpecState reports what one range spec selected.
type rangeSpecState int

const (
	// rangeSpecOK selects at least one byte.
	rangeSpecOK rangeSpecState = iota
	// rangeSpecUnsatisfiable selects no byte of a non-empty file.
	rangeSpecUnsatisfiable
	// rangeSpecIgnored is dropped without effect, e.g. any spec on an
	// empty file.
	rangeSpecIgnored
)

// parseRangeSpec parses one "start-end" or suffix-length spec. A spec that
// selects no byte of a non-empty file reports rangeSpecUnsatisfiable; on an
// empty file the spec is dropped (rangeSpecIgnored) instead, so the caller
// still answers 200 with an empty body.
func parseRangeSpec(ra string, size int64) (httpRange, rangeSpecState, error) {
	i := strings.Index(ra, "-")
	if i < 0 {
		return httpRange{}, rangeSpecIgnored, errors.New("invalid range")
	}
	start, end := strings.TrimSpace(ra[:i]), strings.TrimSpace(ra[i+1:])
	var r httpRange

	if start == "" {
		// suffix-length
		n, err := strconv.ParseInt(end, 10, 64)
		if err != nil || n < 0 {
			return httpRange{}, rangeSpecIgnored, errors.New("invalid range")
		}
		if n == 0 {
			return httpRange{}, rangeSpecUnsatisfiable, nil
		}
		if n > size {
			n = size
		}
		r.start = size - n
		r.length = size - r.start
	} else {
		// start-end
		i, err := strconv.ParseInt(start, 10, 64)
		if err != nil || i < 0 {
			return httpRange{}, rangeSpecIgnored, errors.New("invalid range")
		}
		if end == "" {
			// start-
			r.start = i
			r.length = size - i
		} else {
			// start-end
			j, err := strconv.ParseInt(end, 10, 64)
			if err != nil || j < i {
				return httpRange{}, rangeSpecIgnored, errors.New("invalid range")
			}
			r.start = i
			// Clamp end before computing the length so a huge end cannot
			// overflow it (as net/http does).
			r.length = min(j, size-1) - i + 1
		}
	}
	if r.start >= size {
		// ServeContent ignores any no-overlap range on an empty file (200
		// with an empty body), so do the same for every range form.
		if size != 0 {
			return httpRange{}, rangeSpecUnsatisfiable, nil
		}
		return httpRange{}, rangeSpecIgnored, nil
	}
	if r.start+r.length > size {
		r.length = size - r.start
	}
	return r, rangeSpecOK, nil
}

func ParseRange(s string, size int64) ([]httpRange, error) {
	if !strings.HasPrefix(s, "bytes=") {
		return nil, errors.New("invalid range")
	}

	if strings.Count(s[6:], ",")+1 > 200 {
		// Like ServeContent, ignore headers with too many range specs.
		return nil, nil
	}
	ranges := strings.Split(s[6:], ",")
	result := make([]httpRange, 0, len(ranges))
	unsatisfiable := false

	for _, ra := range ranges {
		ra = strings.TrimSpace(ra)
		if ra == "" {
			continue
		}
		r, state, err := parseRangeSpec(ra, size)
		if err != nil {
			return nil, err
		}
		switch state {
		case rangeSpecUnsatisfiable:
			unsatisfiable = true
		case rangeSpecOK:
			result = append(result, r)
		}
	}
	if unsatisfiable && len(result) == 0 {
		return nil, errRangeUnsatisfiable
	}
	return result, nil
}

// rangeErrorStatus preserves conditional request handling before a JSON 416.
// Neither download handler sets an ETag, so If-Range entity tags cannot match.
func rangeErrorStatus(request *http.Request, modtime time.Time, rangeErr error) int {
	if !errors.Is(rangeErr, errRangeUnsatisfiable) || (request.Method != http.MethodGet && request.Method != http.MethodHead) {
		return http.StatusRequestedRangeNotSatisfiable
	}

	if im := request.Header.Get("If-Match"); im != "" {
		// No response ETag is ever set, so only the wildcard can match.
		if strings.TrimSpace(im) != "*" {
			return http.StatusPreconditionFailed
		}
	} else if ius := request.Header.Get("If-Unmodified-Since"); ius != "" && !modtime.IsZero() && !modtime.Equal(time.Unix(0, 0)) {
		if t, err := http.ParseTime(ius); err == nil && !modtime.Before(t.Add(time.Second)) {
			return http.StatusPreconditionFailed
		}
	}

	if inm := request.Header.Get("If-None-Match"); inm != "" {
		if strings.TrimSpace(inm) == "*" {
			return http.StatusNotModified
		}
	} else if ims := request.Header.Get("If-Modified-Since"); ims != "" && !modtime.IsZero() && !modtime.Equal(time.Unix(0, 0)) {
		// HTTP dates have one-second resolution.
		if t, err := http.ParseTime(ims); err == nil && modtime.Before(t.Add(time.Second)) {
			return http.StatusNotModified
		}
	}

	ifRange := request.Header.Get("If-Range")
	if ifRange == "" {
		return http.StatusRequestedRangeNotSatisfiable
	}
	if strings.HasPrefix(ifRange, `"`) || strings.HasPrefix(ifRange, "W/") {
		return http.StatusOK
	}
	if t, err := http.ParseTime(ifRange); err != nil || modtime.IsZero() || t.Unix() != modtime.Unix() {
		return http.StatusOK
	}
	return http.StatusRequestedRangeNotSatisfiable
}

// handleDownloadRangeError either completes the response or returns a cloned
// request with the Range header removed so the caller can serve the full file.
// A nil result means the response has already been written.
func (c *basicController) handleDownloadRangeError(request *http.Request, rangeHeader string, size int64, modtime time.Time, err error) *http.Request {
	switch rangeErrorStatus(request, modtime, err) {
	case http.StatusNotModified:
		if !modtime.IsZero() {
			c.ctx.Header("Last-Modified", modtime.UTC().Format(http.TimeFormat))
		}
		c.ctx.Status(http.StatusNotModified)
		c.ctx.Writer.WriteHeaderNow()
	case http.StatusPreconditionFailed:
		c.ctx.Status(http.StatusPreconditionFailed)
		c.ctx.Writer.WriteHeaderNow()
	case http.StatusOK:
		request = request.Clone(request.Context())
		request.Header.Del("Range")
		return request
	default:
		c.respondRangeError(rangeHeader, size, err)
	}
	return nil
}

// respondRangeError writes the reply for a Range header the download handlers
// cannot serve. A malformed header keeps the message callers have always seen;
// a well-formed header that selects no byte also reports the real length in
// Content-Range, as RFC 7233 section 4.4 asks.
func (c *basicController) respondRangeError(rangeHeader string, size int64, err error) {
	message := fmt.Sprintf("invalid Range header: %s", rangeHeader)
	if errors.Is(err, errRangeUnsatisfiable) {
		c.ctx.Header("Content-Range", fmt.Sprintf("bytes */%d", size))
		message = fmt.Sprintf("requested range not satisfiable: %s", rangeHeader)
	}
	c.RespondError(http.StatusRequestedRangeNotSatisfiable, model.ErrorCodeUnknown, message)
}
