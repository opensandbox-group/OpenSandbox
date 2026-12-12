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

package syscalls

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/alibaba/opensandbox/nodeagent/pkg/store"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
)

const (
	persistedStreamSchemaVersion = 1
	maxFallbackTombstones        = 4096
)

var (
	persistedStreamPrefix                          = []byte("stream/")
	storeResourceDeletedField, storeHasDeletedFlag = reflect.TypeFor[store.Resource]().FieldByName("Deleted")
)

type podDeletionView interface {
	IsPodDeleted(uid string) bool
}

type persistedStream struct {
	SchemaVersion     int               `json:"schema_version"`
	Resource          api.Resource      `json:"resource"`
	CoverageStartedAt time.Time         `json:"coverage_started_at"`
	Outcome           api.SourceOutcome `json:"outcome"`
	EndEmitted        bool              `json:"end_emitted,omitempty"`
	EndAcked          bool              `json:"end_acked,omitempty"`
}

type durableStream struct {
	resource                                                   api.Resource
	coverageStartedAt                                          time.Time
	outcome                                                    api.SourceOutcome
	persisted                                                  persistedStream
	endEmitted, hasPersisted, finishedInRun, sentEnd, ackedEnd bool
}

func canEvictDurable(d *durableStream) bool {
	return d.ackedEnd && d.finishedInRun && d.sentEnd && !d.hasPersisted
}

func (s *source) storeTracksDeletion() bool {
	if s.store == nil {
		return true
	}
	_, ok := s.store.(podDeletionView)
	return ok || (storeHasDeletedFlag && storeResourceDeletedField.Type.Kind() == reflect.Bool)
}

func (s *source) isPodAPIVisible(podUID string) bool {
	if s.store == nil || podUID == "" {
		return false
	}
	res, found := s.store.GetByUID(podUID)
	if !found {
		return false
	}
	if dv, ok := s.store.(podDeletionView); ok {
		return !dv.IsPodDeleted(podUID)
	}
	return storeHasDeletedFlag && storeResourceDeletedField.Type.Kind() == reflect.Bool && !reflect.ValueOf(&res).Elem().FieldByIndex(storeResourceDeletedField.Index).Bool()
}

func (s *source) forgetFallbackPodLocked(podUID string) {
	if s.store != nil && podUID != "" {
		if s.forgottenInRun == nil {
			s.forgottenInRun = make(map[string]bool)
		}
		s.forgottenInRun[podUID] = true
		s.store.Forget(podUID)
	}
}

func (s *source) shouldRetainCompletedTombstoneLocked(podUID string) (store.Resource, bool) {
	if s.store == nil || podUID == "" {
		return store.Resource{}, false
	}
	res, found := s.store.GetByUID(podUID)
	if s.storeTracksDeletion() {
		return res, found && s.isPodAPIVisible(podUID)
	}
	if found {
		s.forgetFallbackPodLocked(podUID)
		return res, true
	}
	return store.Resource{}, s.forgottenInRun[podUID]
}

func (s *source) releaseCompletedFallbackPod(streamID, podUID string) {
	if !s.storeTracksDeletion() {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		if d := s.durable[streamID]; d != nil && d.ackedEnd {
			s.forgetFallbackPodLocked(podUID)
		}
	}
}

func (s *source) capFallbackTombstonesLocked() {
	if s.storeTracksDeletion() || len(s.durable) <= maxFallbackTombstones {
		return
	}
	var oldestID string
	var oldest *durableStream
	tombstones := 0
	for id, d := range s.durable {
		if d.ackedEnd && d.finishedInRun && d.sentEnd {
			if tombstones++; oldest == nil || d.coverageStartedAt.Before(oldest.coverageStartedAt) || (d.coverageStartedAt.Equal(oldest.coverageStartedAt) && id < oldestID) {
				oldestID, oldest = id, d
			}
		}
	}
	if tombstones > maxFallbackTombstones && oldest != nil && (!oldest.hasPersisted || s.state == nil || s.deleteStream(api.StreamRef{ID: oldestID, Kind: api.RecordKindSyscall}) == nil) {
		delete(s.durable, oldestID)
	}
}

func (s *source) loadStreams() (map[string]*streamRuntime, error) {
	streams := make(map[string]*streamRuntime)
	durable := make(map[string]*durableStream)
	err := s.state.View(func(reader state.SourceStateReader) error {
		return reader.ForEach(func(key, value []byte) error {
			if !bytes.HasPrefix(key, persistedStreamPrefix) {
				return fmt.Errorf("unexpected syscall state key %q", key)
			}
			var persisted persistedStream
			if err := json.Unmarshal(value, &persisted); err != nil {
				return fmt.Errorf("decode syscall stream state %q: %w", key, err)
			}
			if err := validatePersistedStream(key, persisted); err != nil {
				return err
			}
			streamID := streamformat.SyscallStreamID(persisted.Resource.PodUID, persisted.Resource.Container)
			d := newLoadedDurableStream(persisted)
			if !persisted.EndAcked && !persisted.EndEmitted {
				d.outcome.HadSourceGaps = true
				d.outcome.LossReasons = api.AddLossReason(d.outcome.LossReasons, lossReasonRestart)
			}
			durable[streamID] = d
			if !persisted.EndAcked {
				streams[persisted.Resource.PodUID] = &streamRuntime{streamID: streamID, resource: store.Resource{Resource: persisted.Resource}, coverageStartedAt: persisted.CoverageStartedAt, endReady: persisted.EndEmitted}
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	s.stateMu.Lock()
	s.durable, s.forgottenInRun = durable, nil
	s.stateMu.Unlock()
	return streams, nil
}

func (s *source) ensureDurableLocked(stream *streamRuntime) *durableStream {
	if s.durable == nil {
		s.durable = make(map[string]*durableStream)
	}
	streamID := stream.id()
	d := s.durable[streamID]
	if d == nil {
		d = &durableStream{resource: stream.resource.Resource, coverageStartedAt: stream.coverageStartedAt, outcome: stream.initialOutcome.Clone(), endEmitted: stream.endReady}
		s.durable[streamID] = d
	}
	return d
}

func (s *source) syncDurableLocked(streamID string, d *durableStream) error {
	if d.hasPersisted && d.persisted.SchemaVersion == persistedStreamSchemaVersion && d.persisted.Resource == d.resource &&
		d.persisted.CoverageStartedAt.Equal(d.coverageStartedAt) && d.persisted.EndEmitted == d.endEmitted &&
		d.persisted.EndAcked == d.ackedEnd && d.persisted.Outcome.Equal(d.outcome) {
		return nil
	}
	target := persistedStream{SchemaVersion: persistedStreamSchemaVersion, Resource: d.resource, CoverageStartedAt: d.coverageStartedAt, Outcome: d.outcome.Clone(), EndEmitted: d.endEmitted, EndAcked: d.ackedEnd}
	key := persistedStreamKey(streamID)
	raw, err := json.Marshal(target)
	if err != nil {
		return fmt.Errorf("encode syscall stream state: %w", err)
	}
	if err := s.state.Update(func(writer state.SourceStateWriter) error { return writer.Put(key, raw) }); err != nil {
		return fmt.Errorf("persist syscall stream %s: %w", d.resource.PodUID, err)
	}
	d.persisted, d.hasPersisted = target, true
	return nil
}

func (s *source) persistStream(stream *streamRuntime) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	d := s.ensureDurableLocked(stream)
	if d.ackedEnd {
		return nil
	}
	d.endEmitted = stream.endReady
	return s.syncDurableLocked(stream.id(), d)
}

func (s *source) registerReconciledStream(stream *streamRuntime) (bool, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.durable == nil {
		s.durable = make(map[string]*durableStream)
	}
	streamID := stream.id()
	if s.durable[streamID] != nil {
		return false, nil
	}
	if s.store != nil {
		if _, found := s.store.GetByUID(stream.resource.PodUID); !found {
			return false, nil
		}
	}
	d := s.ensureDurableLocked(stream)
	d.endEmitted = stream.endReady
	if err := s.syncDurableLocked(streamID, d); err != nil {
		if !d.hasPersisted {
			delete(s.durable, streamID)
		}
		return false, err
	}
	return true, nil
}

func (s *source) recordSourceGap(stream *streamRuntime, reason string) (bool, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	d := s.ensureDurableLocked(stream)
	if d.ackedEnd {
		return false, nil
	}
	alreadyRecorded := d.outcome.HadSourceGaps && d.hasPersisted && d.persisted.Outcome.HadSourceGaps && slices.Contains(d.persisted.Outcome.LossReasons, reason)
	d.outcome.HadSourceGaps = true
	d.outcome.LossReasons = api.AddLossReason(d.outcome.LossReasons, reason)
	if err := s.syncDurableLocked(stream.id(), d); err != nil {
		return !alreadyRecorded, err
	}
	return !alreadyRecorded, nil
}

func (s *source) clearFinalizedPersistenceLocked(streamID string, d *durableStream) error {
	if d.hasPersisted {
		if err := s.deleteStream(api.StreamRef{ID: streamID, Kind: api.RecordKindSyscall}); err != nil {
			return fmt.Errorf("delete finalized syscall stream state: %w", err)
		}
		d.hasPersisted = false
	}
	if s.store != nil && d.resource.PodUID != "" {
		s.store.Forget(d.resource.PodUID)
	}
	return nil
}

func (s *source) retireAckedDurableLocked(streamID string, d *durableStream, ignoreDeleteErr bool) error {
	if _, retain := s.shouldRetainCompletedTombstoneLocked(d.resource.PodUID); !retain {
		if err := s.clearFinalizedPersistenceLocked(streamID, d); err != nil {
			if !ignoreDeleteErr {
				return err
			}
			if s.store != nil && d.resource.PodUID != "" {
				s.store.Forget(d.resource.PodUID)
			}
		}
	}
	if canEvictDurable(d) {
		delete(s.durable, streamID)
	}
	return nil
}

func (s *source) prepareStreamEnd(stream *streamRuntime) (api.SourceOutcome, bool, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	streamID, d := stream.id(), s.ensureDurableLocked(stream)
	if d.ackedEnd {
		d.finishedInRun, d.sentEnd = true, true
		return api.SourceOutcome{}, true, s.retireAckedDurableLocked(streamID, d, false)
	}
	prevEndEmitted := d.endEmitted
	d.endEmitted = true
	if err := s.syncDurableLocked(streamID, d); err != nil {
		d.endEmitted = prevEndEmitted
		return api.SourceOutcome{}, false, err
	}
	d.finishedInRun = true
	return d.outcome.Clone(), false, nil
}

func (s *source) hasDurableStream(streamID string) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.durable[streamID] != nil
}

func (s *source) peekQueuedEnd(streamID string) (api.SourceOutcome, bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	d := s.durable[streamID]
	if d == nil {
		return api.SourceOutcome{}, false
	}
	if d.ackedEnd {
		d.sentEnd = true
		_ = s.retireAckedDurableLocked(streamID, d, true)
		return api.SourceOutcome{}, true
	}
	return d.outcome.Clone(), false
}

func (s *source) markEndSent(streamID string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if d := s.durable[streamID]; d != nil {
		d.sentEnd = true
		if canEvictDurable(d) {
			delete(s.durable, streamID)
		}
	}
}

func (s *source) outcomeFor(stream *streamRuntime) api.SourceOutcome {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if d := s.durable[stream.id()]; d != nil {
		return d.outcome.Clone()
	}
	return stream.initialOutcome.Clone()
}

func (s *source) recordIntentionalDrops(dropReasons map[string][]string) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.durable == nil {
		s.durable = make(map[string]*durableStream)
	}
	for streamID, reasons := range dropReasons {
		d := s.durable[streamID]
		if d == nil {
			var err error
			if d, err = s.tryLoadDurableStreamLocked(streamID); err != nil {
				return err
			}
			if d == nil {
				return api.Permanent(fmt.Errorf("unknown syscall stream %q", streamID))
			}
		}
		if d.ackedEnd {
			continue
		}
		prevOutcome := d.outcome.Clone()
		d.outcome.HadDrops = true
		for _, reason := range reasons {
			d.outcome.LossReasons = api.AddLossReason(d.outcome.LossReasons, reason)
		}
		if err := s.syncDurableLocked(streamID, d); err != nil {
			d.outcome = prevOutcome
			return err
		}
	}
	return nil
}

func (s *source) tryLoadDurableStreamLocked(streamID string) (*durableStream, error) {
	if s.state == nil {
		return nil, nil
	}
	key := persistedStreamKey(streamID)
	var raw []byte
	var found bool
	if err := s.state.View(func(r state.SourceStateReader) (e error) { raw, found, e = r.Get(key); return }); err != nil || !found {
		return nil, err
	}
	var persisted persistedStream
	if err := json.Unmarshal(raw, &persisted); err != nil {
		return nil, fmt.Errorf("decode syscall stream state %q: %w", key, err)
	}
	if err := validatePersistedStream(key, persisted); err != nil {
		return nil, err
	}
	d := newLoadedDurableStream(persisted)
	s.durable[streamID] = d
	return d, nil
}

func newLoadedDurableStream(persisted persistedStream) *durableStream {
	persistedCopy := persisted
	persistedCopy.Outcome = persisted.Outcome.Clone()
	return &durableStream{
		resource: persisted.Resource, coverageStartedAt: persisted.CoverageStartedAt, outcome: persisted.Outcome.Clone(),
		persisted: persistedCopy, endEmitted: persisted.EndEmitted || persisted.EndAcked, hasPersisted: true,
		finishedInRun: persisted.EndAcked, sentEnd: persisted.EndAcked, ackedEnd: persisted.EndAcked,
	}
}

func (s *source) acknowledgeStreamEnd(streamRef api.StreamRef, trackInMemory bool) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.durable == nil {
		s.durable = make(map[string]*durableStream)
	}
	d := s.durable[streamRef.ID]
	if d == nil && s.state != nil {
		loaded, err := s.tryLoadDurableStreamLocked(streamRef.ID)
		if err != nil {
			return err
		}
		d = loaded
	}
	if d == nil {
		podUID, container, ok := parseSyscallStreamID(streamRef.ID)
		if !ok {
			return api.Permanent(errors.New("syscalls end token identity is invalid"))
		}
		if res, retain := s.shouldRetainCompletedTombstoneLocked(podUID); retain {
			resource := res.Resource
			resource.PodUID, resource.Container = podUID, container
			d = &durableStream{
				resource: resource, coverageStartedAt: s.currentTime().UTC().Truncate(time.Second),
				outcome:    api.SourceOutcome{HadSourceGaps: true, LossReasons: []string{lossReasonRestart}},
				endEmitted: true, finishedInRun: true, sentEnd: true, ackedEnd: true,
			}
			if s.state != nil {
				if err := s.syncDurableLocked(streamRef.ID, d); err != nil {
					return fmt.Errorf("persist finalized syscall stream tombstone: %w", err)
				}
			}
			s.durable[streamRef.ID] = d
			s.capFallbackTombstonesLocked()
			return nil
		}
		if s.store != nil {
			s.store.Forget(podUID)
		}
		if trackInMemory {
			s.durable[streamRef.ID] = &durableStream{resource: api.Resource{PodUID: podUID, Container: container}, endEmitted: true, finishedInRun: true, sentEnd: true, ackedEnd: true}
		}
		return nil
	}
	if _, retain := s.shouldRetainCompletedTombstoneLocked(d.resource.PodUID); retain {
		if d.ackedEnd && d.hasPersisted && d.persisted.EndAcked {
			return nil
		}
		prevEndEmitted, prevAckedEnd := d.endEmitted, d.ackedEnd
		d.endEmitted, d.ackedEnd = true, true
		if err := s.syncDurableLocked(streamRef.ID, d); err != nil {
			d.endEmitted, d.ackedEnd = prevEndEmitted, prevAckedEnd
			return fmt.Errorf("persist finalized syscall stream tombstone: %w", err)
		}
		s.capFallbackTombstonesLocked()
		return nil
	}
	if err := s.clearFinalizedPersistenceLocked(streamRef.ID, d); err != nil {
		return err
	}
	d.ackedEnd = true
	if !trackInMemory {
		delete(s.durable, streamRef.ID)
	}
	return nil
}

func (s *source) pruneCompletedStreams(seen map[string]bool) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	tracksDeletion := s.storeTracksDeletion()
	if !tracksDeletion && seen == nil {
		return nil
	}
	var errs []error
	for streamID, d := range s.durable {
		if !d.ackedEnd || !d.finishedInRun || !d.sentEnd {
			continue
		}
		podUID := d.resource.PodUID
		if tracksDeletion {
			if s.isPodAPIVisible(podUID) {
				continue
			}
		} else if seen[podUID] {
			s.forgetFallbackPodLocked(podUID)
			continue
		} else if _, retain := s.shouldRetainCompletedTombstoneLocked(podUID); retain {
			continue
		}
		if err := s.clearFinalizedPersistenceLocked(streamID, d); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(s.durable, streamID)
	}
	return errors.Join(errs...)
}

func (s *source) deleteStream(streamRef api.StreamRef) error {
	return s.state.Update(func(writer state.SourceStateWriter) error {
		return writer.Delete(persistedStreamKey(streamRef.ID))
	})
}

func validatePersistedStream(key []byte, persisted persistedStream) error {
	if persisted.SchemaVersion != persistedStreamSchemaVersion {
		return fmt.Errorf("unsupported syscall stream state version %d", persisted.SchemaVersion)
	}
	resource := persisted.Resource
	if resource.PodUID == "" || resource.Container == "" || (!persisted.EndAcked && (resource.SandboxID == "" || resource.ClusterName == "" || resource.Namespace == "" || resource.PodName == "" || resource.NodeName == "")) {
		return fmt.Errorf("persisted syscall stream %q has incomplete resource identity", key)
	}
	if persisted.CoverageStartedAt.IsZero() || persisted.CoverageStartedAt.Location() != time.UTC || persisted.CoverageStartedAt.Nanosecond() != 0 {
		return fmt.Errorf("persisted syscall stream %q has invalid coverage boundary", key)
	}
	if persisted.EndAcked && !persisted.EndEmitted {
		return fmt.Errorf("persisted syscall stream %q is acknowledged before end emission", key)
	}
	if !persisted.Outcome.HadSourceGaps {
		return fmt.Errorf("persisted syscall stream %q must retain incomplete coverage", key)
	}
	if len(persisted.Outcome.LossReasons) == 0 {
		return fmt.Errorf("persisted syscall stream %q has no loss reasons", key)
	}
	for _, reason := range persisted.Outcome.LossReasons {
		if reason == "" || !utf8.ValidString(reason) {
			return fmt.Errorf("persisted syscall stream %q has invalid loss reason", key)
		}
	}
	wantKey := persistedStreamKey(streamformat.SyscallStreamID(resource.PodUID, resource.Container))
	if !bytes.Equal(key, wantKey) {
		return fmt.Errorf("persisted syscall stream key %q does not match resource identity", key)
	}
	return nil
}

func persistedStreamKey(streamID string) []byte {
	return append(append([]byte(nil), persistedStreamPrefix...), streamID...)
}
