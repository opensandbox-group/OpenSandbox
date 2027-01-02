// Copyright 2025 The OpenSandbox Authors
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

package model

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

type FileInfo struct {
	Path       string    `json:"path,omitempty"`
	Type       string    `json:"type,omitempty"`
	Size       int64     `json:"size"`
	ModifiedAt time.Time `json:"modified_at,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitempty"`
	Permission `json:",inline"`
}

// FileModificationTime preserves the instant when FileInfo is encoded as JSON.
// Go's RFC 3339 encoder truncates historical UTC offsets to whole minutes.
func FileModificationTime(t time.Time) time.Time {
	if _, offset := t.Zone(); offset%60 != 0 {
		return t.UTC()
	}
	return t
}

type FileMetadata struct {
	Path       string     `json:"path,omitempty"`
	ModifiedAt *time.Time `json:"modified_at,omitempty"`
	Permission `json:",inline"`
}

// time.Parse accepts single-digit hours, comma fractions and out-of-range
// offsets, and silently drops fractional digits beyond nanoseconds.
var uploadTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func (m *FileMetadata) UnmarshalJSON(data []byte) error {
	type metadata FileMetadata
	var raw struct {
		metadata
		ModifiedAt *string `json:"modified_at"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.ModifiedAt != nil {
		stamp, err := time.Parse(time.RFC3339Nano, *raw.ModifiedAt)
		if err != nil || !uploadTimestamp.MatchString(*raw.ModifiedAt) {
			return errors.New("modified_at must be an RFC 3339 timestamp with at most 9 fractional digits")
		}
		raw.metadata.ModifiedAt = &stamp
	}
	*m = FileMetadata(raw.metadata)
	return nil
}

type Permission struct {
	Owner string `json:"owner"`
	Group string `json:"group"`
	Mode  int    `json:"mode"`
}

type RenameFileItem struct {
	Src  string `json:"src,omitempty"`
	Dest string `json:"dest,omitempty"`
}

type ReplaceFileContentItem struct {
	Old string `json:"old,omitempty"`
	New string `json:"new,omitempty"`
}

type ReplaceFileContentResult struct {
	ReplacedCount int `json:"replacedCount"`
}
