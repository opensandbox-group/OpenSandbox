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

package oss

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"hash/crc64"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alibaba/opensandbox/nodeagent/pkg/api"
	"github.com/alibaba/opensandbox/nodeagent/pkg/identity"
	"github.com/alibaba/opensandbox/nodeagent/pkg/marker"
	"github.com/alibaba/opensandbox/nodeagent/pkg/state"
	"github.com/alibaba/opensandbox/nodeagent/pkg/streamformat"
	aliyunoss "github.com/aliyun/aliyun-oss-go-sdk/oss"
)

type mockStoredObject struct {
	data        []byte
	contentType string
	objectType  string
	metadata    map[string]string
}

type mockFaultAction int

const (
	faultNone mockFaultAction = iota
	faultAppendFailBeforeWrite
	faultAppendFailAfterWrite
	faultAppendCorruptWire
	faultAppendCorruptStorageDirect
	faultAppendCorruptStorageAfterWrite
	faultHead503
	faultPutMarkerFailAfterWrite
)

type mockOSSServer struct {
	mu                sync.Mutex
	bucket            string
	versioningStatus  string
	lifecyclePrefixes []string
	hasLifecycle      bool
	objects           map[string]mockStoredObject

	appendMD5Checked int
	putMD5Checked    int

	appendQueue    []mockFaultAction
	headQueue      []mockFaultAction
	putMarkerQueue []mockFaultAction
	decideFault    func(op string) mockFaultAction
}

func newMockOSSServer(t *testing.T, bucket string) (*mockOSSServer, *httptest.Server) {
	t.Helper()
	mock := &mockOSSServer{
		bucket:  bucket,
		objects: make(map[string]mockStoredObject),
	}
	srv := httptest.NewServer(http.HandlerFunc(mock.serveHTTP))
	t.Cleanup(srv.Close)
	return mock, srv
}

func (m *mockOSSServer) popFaultLocked(op string) mockFaultAction {
	switch op {
	case "append":
		if len(m.appendQueue) > 0 {
			act := m.appendQueue[0]
			m.appendQueue = m.appendQueue[1:]
			return act
		}
	case "head":
		if len(m.headQueue) > 0 {
			act := m.headQueue[0]
			m.headQueue = m.headQueue[1:]
			return act
		}
	case "put-marker":
		if len(m.putMarkerQueue) > 0 {
			act := m.putMarkerQueue[0]
			m.putMarkerQueue = m.putMarkerQueue[1:]
			return act
		}
	}
	if m.decideFault != nil {
		return m.decideFault(op)
	}
	return faultNone
}

func writeOSSErrorXML(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set(aliyunoss.HTTPHeaderOssRequestID, "mock-req-id")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<?xml version=\"1.0\" encoding=\"UTF-8\"?><Error><Code>%s</Code><Message>%s</Message><RequestId>mock-req-id</RequestId></Error>", xmlEscape(code), xmlEscape(message))
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func (m *mockOSSServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(trimmed, "/")
	if bucket != m.bucket {
		writeOSSErrorXML(w, http.StatusNotFound, "NoSuchBucket", "bucket does not exist")
		return
	}

	rawQuery := r.URL.RawQuery
	if key == "" {
		m.serveBucket(w, r, rawQuery)
		return
	}
	switch r.Method {
	case http.MethodPost:
		if strings.Contains(rawQuery, "append") {
			m.serveAppend(w, r, key)
			return
		}
		writeOSSErrorXML(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported POST")
	case http.MethodHead:
		m.serveHead(w, key)
	case http.MethodPut:
		m.servePut(w, r, key)
	case http.MethodGet:
		m.serveGet(w, key)
	default:
		writeOSSErrorXML(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported method")
	}
}

func (m *mockOSSServer) serveBucket(w http.ResponseWriter, _ *http.Request, rawQuery string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set(aliyunoss.HTTPHeaderOssRequestID, "mock-req-id")
	switch {
	case strings.Contains(rawQuery, "versioning"):
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		if m.versioningStatus == "" {
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><VersioningConfiguration></VersioningConfiguration>`)
		} else {
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><VersioningConfiguration><Status>%s</Status></VersioningConfiguration>`, xmlEscape(m.versioningStatus))
		}
	case strings.Contains(rawQuery, "worm"):
		writeOSSErrorXML(w, http.StatusNotFound, "NoSuchWORMConfiguration", "no worm configuration")
	case strings.Contains(rawQuery, "lifecycle"):
		if !m.hasLifecycle {
			writeOSSErrorXML(w, http.StatusNotFound, "NoSuchLifecycle", "no lifecycle configuration")
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		var buf bytes.Buffer
		buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?><LifecycleConfiguration>`)
		for i, prefix := range m.lifecyclePrefixes {
			fmt.Fprintf(&buf, `<Rule><ID>rule-%d</ID><Prefix>%s</Prefix><Status>Enabled</Status><Expiration><Days>7</Days></Expiration></Rule>`, i, xmlEscape(prefix))
		}
		buf.WriteString(`</LifecycleConfiguration>`)
		_, _ = w.Write(buf.Bytes())
	default:
		writeOSSErrorXML(w, http.StatusNotImplemented, "NotImplemented", "unsupported bucket query")
	}
}

func (m *mockOSSServer) serveAppend(w http.ResponseWriter, r *http.Request, key string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeOSSErrorXML(w, http.StatusBadRequest, "IncompleteBody", err.Error())
		return
	}
	gotMD5 := r.Header.Get(aliyunoss.HTTPHeaderContentMD5)
	if gotMD5 == "" {
		writeOSSErrorXML(w, http.StatusBadRequest, "InvalidDigest", "missing Content-MD5 header")
		return
	}

	posStr := r.URL.Query().Get("position")
	pos, err := strconv.ParseInt(posStr, 10, 64)
	if err != nil || pos < 0 {
		writeOSSErrorXML(w, http.StatusBadRequest, "InvalidArgument", "invalid position")
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.appendMD5Checked++

	action := m.popFaultLocked("append")
	if action == faultAppendFailBeforeWrite {
		writeOSSErrorXML(w, http.StatusServiceUnavailable, "ServiceUnavailable", "injected append failure before write")
		return
	}
	if action == faultAppendCorruptWire && len(body) > 0 {
		body[len(body)-1] ^= 0xff
	}

	sum := md5.Sum(body)
	wantMD5 := base64.StdEncoding.EncodeToString(sum[:])
	if gotMD5 != wantMD5 {
		writeOSSErrorXML(w, http.StatusBadRequest, "BadDigest", "Content-MD5 mismatch")
		return
	}

	obj, exists := m.objects[key]
	if exists && obj.objectType != appendableObjectType {
		writeOSSErrorXML(w, http.StatusConflict, "ObjectNotAppendable", "not appendable")
		return
	}
	if int64(len(obj.data)) != pos {
		writeOSSErrorXML(w, http.StatusConflict, "PositionNotEqualToLength", "position mismatch")
		return
	}

	if pos == 0 {
		meta := make(map[string]string)
		prefix := strings.ToLower(aliyunoss.HTTPHeaderOssMetaPrefix)
		for headerKey, values := range r.Header {
			lower := strings.ToLower(headerKey)
			if strings.HasPrefix(lower, prefix) && len(values) > 0 {
				meta[strings.TrimPrefix(lower, prefix)] = values[0]
			}
		}
		obj = mockStoredObject{
			contentType: r.Header.Get("Content-Type"),
			objectType:  appendableObjectType,
			metadata:    meta,
		}
	}

	toWrite := append([]byte(nil), body...)
	if (action == faultAppendCorruptStorageDirect || action == faultAppendCorruptStorageAfterWrite) && len(toWrite) > 0 {
		toWrite[len(toWrite)-1] ^= 0x55
	}
	obj.data = append(obj.data, toWrite...)
	m.objects[key] = obj

	if action == faultAppendFailAfterWrite || action == faultAppendCorruptStorageAfterWrite {
		writeOSSErrorXML(w, http.StatusInternalServerError, "InternalError", "injected post-write transport/server failure")
		return
	}

	crc := strconv.FormatUint(crc64.Checksum(obj.data, ecmaTable), 10)
	w.Header().Set(aliyunoss.HTTPHeaderOssRequestID, "mock-req-id")
	w.Header().Set(aliyunoss.HTTPHeaderOssNextAppendPosition, strconv.FormatInt(int64(len(obj.data)), 10))
	w.Header().Set(aliyunoss.HTTPHeaderOssCRC64, crc)
	w.WriteHeader(http.StatusOK)
}

func (m *mockOSSServer) serveHead(w http.ResponseWriter, key string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.popFaultLocked("head") == faultHead503 {
		w.Header().Set(aliyunoss.HTTPHeaderOssRequestID, "mock-req-id")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	obj, exists := m.objects[key]
	if !exists {
		w.Header().Set(aliyunoss.HTTPHeaderOssRequestID, "mock-req-id")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	crc := strconv.FormatUint(crc64.Checksum(obj.data, ecmaTable), 10)
	w.Header().Set(aliyunoss.HTTPHeaderOssRequestID, "mock-req-id")
	w.Header().Set("Content-Type", obj.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set(ossObjectTypeHeader, obj.objectType)
	w.Header().Set(aliyunoss.HTTPHeaderOssCRC64, crc)
	if obj.objectType == appendableObjectType {
		w.Header().Set(aliyunoss.HTTPHeaderOssNextAppendPosition, strconv.Itoa(len(obj.data)))
	}
	for metaKey, value := range obj.metadata {
		w.Header().Set(aliyunoss.HTTPHeaderOssMetaPrefix+metaKey, value)
	}
	w.WriteHeader(http.StatusOK)
}

func (m *mockOSSServer) servePut(w http.ResponseWriter, r *http.Request, key string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeOSSErrorXML(w, http.StatusBadRequest, "IncompleteBody", err.Error())
		return
	}
	gotMD5 := r.Header.Get(aliyunoss.HTTPHeaderContentMD5)
	if gotMD5 == "" {
		writeOSSErrorXML(w, http.StatusBadRequest, "InvalidDigest", "missing Content-MD5 header")
		return
	}
	sum := md5.Sum(body)
	if gotMD5 != base64.StdEncoding.EncodeToString(sum[:]) {
		writeOSSErrorXML(w, http.StatusBadRequest, "BadDigest", "Content-MD5 mismatch")
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.putMD5Checked++

	if r.Header.Get("X-Oss-Forbid-Overwrite") == "true" {
		if _, exists := m.objects[key]; exists {
			writeOSSErrorXML(w, http.StatusConflict, "FileAlreadyExists", "object already exists")
			return
		}
	}
	m.objects[key] = mockStoredObject{
		data:        append([]byte(nil), body...),
		contentType: r.Header.Get("Content-Type"),
		objectType:  "Normal",
	}
	if m.popFaultLocked("put-marker") == faultPutMarkerFailAfterWrite {
		writeOSSErrorXML(w, http.StatusInternalServerError, "InternalError", "injected post-put failure")
		return
	}
	crc := strconv.FormatUint(crc64.Checksum(body, ecmaTable), 10)
	w.Header().Set(aliyunoss.HTTPHeaderOssRequestID, "mock-req-id")
	w.Header().Set(aliyunoss.HTTPHeaderOssCRC64, crc)
	w.WriteHeader(http.StatusOK)
}

func (m *mockOSSServer) serveGet(w http.ResponseWriter, key string) {
	m.mu.Lock()
	obj, exists := m.objects[key]
	m.mu.Unlock()
	if !exists {
		writeOSSErrorXML(w, http.StatusNotFound, "NoSuchKey", "key not found")
		return
	}
	crc := strconv.FormatUint(crc64.Checksum(obj.data, ecmaTable), 10)
	w.Header().Set(aliyunoss.HTTPHeaderOssRequestID, "mock-req-id")
	w.Header().Set("Content-Type", obj.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set(aliyunoss.HTTPHeaderOssCRC64, crc)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(obj.data)
}

func mockTargetID(t *testing.T, srv *httptest.Server, bucket, prefix, cluster string) string {
	t.Helper()
	targetID, err := identity.OSSTargetID("https://"+srv.Listener.Addr().String(), bucket, prefix, cluster)
	if err != nil {
		t.Fatal(err)
	}
	return targetID
}

func newMockedOSSSink(t *testing.T, srv *httptest.Server, bucket, prefix, cluster string, maxObjectBytes int64) (*ossSink, *state.DB, string) {
	t.Helper()
	targetID := mockTargetID(t, srv, bucket, prefix, cluster)
	db, err := state.Open(t.TempDir(), targetID, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sink, err := newOSSSink(ossConfig{
		Endpoint:        srv.URL,
		Bucket:          bucket,
		Prefix:          prefix,
		ClusterID:       cluster,
		AccessKeyID:     "test-ak",
		AccessKeySecret: "test-sk",
		WriterID:        db.WriterID(),
		TargetID:        targetID,
		MaxObjectBytes:  maxObjectBytes,
		Timeout:         2 * time.Second,
	}, db)
	if err != nil {
		t.Fatal(err)
	}
	return sink, db, targetID
}

func TestMockOSSEndToEndAllBuiltInStreamFormats(t *testing.T) {
	mock, srv := newMockOSSServer(t, "test-bucket")
	sink, _, targetID := newMockedOSSSink(t, srv, "test-bucket", "logs", "prod", 64)

	coverageStart := time.Date(2026, 7, 23, 9, 58, 0, 0, time.UTC)
	finalizedAt := time.Date(2026, 7, 23, 10, 5, 0, 0, time.UTC)

	// 1. vm-console stream (empty PodName, PodUID, Container; binary console output across rollover).
	vmResource := api.Resource{
		SandboxID:   "sb-vm-1",
		ClusterName: "prod",
		Namespace:   "default",
		NodeName:    "node-vm-1",
	}
	vmRef := api.StreamRef{ID: "vm-console/fc-uid-001", Kind: api.RecordKindVMConsole}
	vmMeta := api.StreamMetadata{"sandbox-uid": "fc-uid-001"}
	vmChunks := [][]byte{
		[]byte("booting microvm\r\n\x00ttyS0 ready\r\n"),
		[]byte("init started; pid=1; status=healthy\r\n"),
		[]byte("shutdown complete\r\n"),
	}
	var wantVMBytes []byte
	for idx, chunk := range vmChunks {
		wantVMBytes = append(wantVMBytes, chunk...)
		batch := api.Batch{
			StreamRef: vmRef,
			Metadata:  vmMeta,
			Items: []api.BatchItem{{
				RecordID: fmt.Sprintf("vm-%d", idx),
				Record:   api.Record{Kind: api.RecordKindVMConsole, Body: chunk, Resource: vmResource},
			}},
		}
		if err := sink.Consume(context.Background(), batch); err != nil {
			t.Fatalf("vm-console Consume(%d): %v", idx, err)
		}
	}
	vmFinalize := api.FinalizeRequest{
		FinalizeID:        identity.FinalizeID(vmRef.ID, 1, targetID),
		TargetID:          targetID,
		StreamRef:         vmRef,
		Revision:          1,
		CoverageStartedAt: coverageStart,
		Resource:          vmResource,
		Metadata:          vmMeta,
		FinalizedAt:       finalizedAt,
	}
	if err := sink.Finalize(context.Background(), vmFinalize); err != nil {
		t.Fatalf("vm-console Finalize: %v", err)
	}

	// 2. container-logs stream.
	podResource := api.Resource{
		SandboxID:   "sb-pod-1",
		ClusterName: "prod",
		Namespace:   "default",
		PodName:     "sb-pod-1-0",
		PodUID:      "pod-uid-001",
		NodeName:    "node-1",
		Container:   "sandbox",
	}
	logRef := api.StreamRef{ID: "container-logs/pod-uid-001/sandbox", Kind: api.RecordKindContainerLog}
	logMeta := api.StreamMetadata{streamformat.ContainerLogDirectoryMetadata: "/var/log/pods/default_sb-pod-1-0_pod-uid-001/sandbox"}
	logBatch := api.Batch{
		StreamRef: logRef,
		Metadata:  logMeta,
		Items: []api.BatchItem{{
			RecordID: "log-0",
			Record: api.Record{
				Kind:       api.RecordKindContainerLog,
				Timestamp:  time.Date(2026, 7, 23, 10, 0, 0, 0, time.UTC),
				Body:       []byte("container stdout line"),
				Resource:   podResource,
				Attributes: map[string]string{"stream": "stdout"},
			},
		}},
	}
	if err := sink.Consume(context.Background(), logBatch); err != nil {
		t.Fatalf("container-logs Consume: %v", err)
	}
	if err := sink.Finalize(context.Background(), api.FinalizeRequest{
		FinalizeID:        identity.FinalizeID(logRef.ID, 1, targetID),
		TargetID:          targetID,
		StreamRef:         logRef,
		Revision:          1,
		CoverageStartedAt: coverageStart,
		Resource:          podResource,
		Metadata:          logMeta,
		FinalizedAt:       finalizedAt,
	}); err != nil {
		t.Fatalf("container-logs Finalize: %v", err)
	}

	// 3. syscalls stream.
	sysRef := api.StreamRef{ID: streamformat.SyscallStreamID(podResource.PodUID, podResource.Container), Kind: api.RecordKindSyscall}
	sysBatch := api.Batch{
		StreamRef: sysRef,
		Items: []api.BatchItem{{
			RecordID: "sys-0",
			Record: api.Record{
				Kind:     api.RecordKindSyscall,
				Body:     []byte(`{"syscall":"execve","pid":42}`),
				Resource: podResource,
			},
		}},
	}
	if err := sink.Consume(context.Background(), sysBatch); err != nil {
		t.Fatalf("syscalls Consume: %v", err)
	}
	if err := sink.Finalize(context.Background(), api.FinalizeRequest{
		FinalizeID:        identity.FinalizeID(sysRef.ID, 1, targetID),
		TargetID:          targetID,
		StreamRef:         sysRef,
		Revision:          1,
		CoverageStartedAt: coverageStart,
		Resource:          podResource,
		FinalizedAt:       finalizedAt,
	}); err != nil {
		t.Fatalf("syscalls Finalize: %v", err)
	}

	// Verify VM console marker, headers, and reassembled bytes.
	vmFormat, err := streamformat.Lookup(api.RecordKindVMConsole)
	if err != nil {
		t.Fatal(err)
	}
	vmMarkerKey, err := finalizationKey(vmFormat, "logs", vmRef, vmResource, vmMeta, 1)
	if err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.appendMD5Checked != 5 || mock.putMD5Checked != 3 {
		t.Fatalf("MD5 checks: append=%d put=%d", mock.appendMD5Checked, mock.putMD5Checked)
	}
	vmDecoded, err := marker.Decode(mock.objects[vmMarkerKey].data)
	if err != nil {
		t.Fatalf("marker.Decode(vm-console): %v", err)
	}
	if len(vmDecoded.Objects) < 2 {
		t.Fatalf("expected multi-generation rollover for vm-console, got %d objects", len(vmDecoded.Objects))
	}
	var gotVMBytes []byte
	for _, obj := range vmDecoded.Objects {
		stored, exists := mock.objects[obj.Key]
		if !exists {
			t.Fatalf("missing VM console object %q", obj.Key)
		}
		for _, omitted := range []string{"k8s-pod-name", "k8s-pod-uid", "k8s-container-name"} {
			if _, hasKey := stored.metadata[omitted]; hasKey {
				t.Fatalf("vm-console object %q unexpectedly contains metadata %q", obj.Key, omitted)
			}
		}
		if stored.metadata["sandbox-uid"] != "fc-uid-001" {
			t.Fatalf("vm-console object %q sandbox-uid=%q", obj.Key, stored.metadata["sandbox-uid"])
		}
		wantCRC := strconv.FormatUint(crc64.Checksum(stored.data, ecmaTable), 10)
		if obj.CRC64 != wantCRC || obj.Size != int64(len(stored.data)) {
			t.Fatalf("object %+v mismatches stored size=%d crc=%s", obj, len(stored.data), wantCRC)
		}
		gotVMBytes = append(gotVMBytes, stored.data...)
	}
	if !bytes.Equal(gotVMBytes, wantVMBytes) {
		t.Fatalf("reassembled vm-console bytes=%q want=%q", gotVMBytes, wantVMBytes)
	}
}

func TestMockOSSLifecyclePreflightPrefixBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prefixes  []string
		wantAllow bool
	}{
		{name: "empty bucket-wide prefix", prefixes: []string{""}, wantAllow: false},
		{name: "root slash prefix", prefixes: []string{"/"}, wantAllow: false},
		{name: "partial string prefix log", prefixes: []string{"log"}, wantAllow: false},
		{name: "leading slash partial prefix /log", prefixes: []string{"/log"}, wantAllow: false},
		{name: "parent prefix logs", prefixes: []string{"logs"}, wantAllow: false},
		{name: "parent prefix logs/", prefixes: []string{"logs/"}, wantAllow: false},
		{name: "partial cluster prefix logs/pro", prefixes: []string{"logs/pro"}, wantAllow: false},
		{name: "exact cluster without slash logs/prod", prefixes: []string{"logs/prod"}, wantAllow: false},
		{name: "exact managed prefix logs/prod/", prefixes: []string{"logs/prod/"}, wantAllow: false},
		{name: "descendant prefix logs/prod/default", prefixes: []string{"logs/prod/default"}, wantAllow: false},
		{name: "disjoint root other", prefixes: []string{"other"}, wantAllow: true},
		{name: "disjoint sibling cluster logs/prod-b", prefixes: []string{"logs/prod-b", "logs/prod-b/", "archive/logs/prod/"}, wantAllow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, srv := newMockOSSServer(t, "lifecycle-bucket")
			mock.hasLifecycle = true
			mock.lifecyclePrefixes = tc.prefixes

			targetID := mockTargetID(t, srv, "lifecycle-bucket", "logs", "prod")
			db, err := state.Open(t.TempDir(), targetID, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()

			_, err = newOSSSink(ossConfig{
				Endpoint:        srv.URL,
				Bucket:          "lifecycle-bucket",
				Prefix:          "logs",
				ClusterID:       "prod",
				AccessKeyID:     "ak",
				AccessKeySecret: "sk",
				WriterID:        db.WriterID(),
				TargetID:        targetID,
				MaxObjectBytes:  1 << 20,
				Timeout:         time.Second,
			}, db)
			if tc.wantAllow {
				if err != nil {
					t.Fatalf("unexpected preflight error for %v: %v", tc.prefixes, err)
				}
				return
			}
			if err == nil || api.IsRetryableError(err) || !strings.Contains(err.Error(), "overlaps managed prefix") {
				t.Fatalf("prefixes=%v err=%v retryable=%v", tc.prefixes, err, api.IsRetryableError(err))
			}
		})
	}
}

func TestMockOSSIntegrityRejectsCorruptedBytesAndHealsMD5WireFlips(t *testing.T) {
	t.Run("wire-flip-caught-by-content-md5-and-healed-on-retry", func(t *testing.T) {
		mock, srv := newMockOSSServer(t, "md5-bucket")
		mock.appendQueue = []mockFaultAction{faultAppendCorruptWire}
		sink, _, targetID := newMockedOSSSink(t, srv, "md5-bucket", "logs", "prod-a", 1<<20)

		batch, resource := testOSSBatch()
		err := sink.Consume(context.Background(), batch)
		if err == nil || !api.IsRetryableError(err) {
			t.Fatalf("expected retryable BadDigest failure, got err=%v retryable=%v", err, api.IsRetryableError(err))
		}
		if err := sink.Consume(context.Background(), batch); err != nil {
			t.Fatalf("retry after Content-MD5 rejection failed: %v", err)
		}
		req := api.FinalizeRequest{
			FinalizeID:        identity.FinalizeID(batch.StreamRef.ID, 1, targetID),
			TargetID:          targetID,
			StreamRef:         batch.StreamRef,
			Revision:          1,
			CoverageStartedAt: time.Date(2026, 7, 23, 9, 58, 0, 0, time.UTC),
			Resource:          resource,
			Metadata:          batch.Metadata,
			FinalizedAt:       time.Date(2026, 7, 23, 10, 5, 0, 0, time.UTC),
		}
		if err := sink.Finalize(context.Background(), req); err != nil {
			t.Fatalf("Finalize failed: %v", err)
		}
		mock.mu.Lock()
		got := mock.objects[objectKey("logs", resource, 0)].data
		mock.mu.Unlock()
		if want := mustEncodeBatch(t, batch); !bytes.Equal(got, want) {
			t.Fatalf("got=%q want=%q", got, want)
		}
	})

	for _, mode := range []struct {
		name        string
		appendFault mockFaultAction
		headFaults  []mockFaultAction
	}{
		{name: "corrupted-on-direct-append", appendFault: faultAppendCorruptStorageDirect},
		{name: "corrupted-with-lost-response-and-transient-head-503", appendFault: faultAppendCorruptStorageAfterWrite, headFaults: []mockFaultAction{faultHead503}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			mock, srv := newMockOSSServer(t, "crc-bucket")
			mock.appendQueue = []mockFaultAction{mode.appendFault}
			mock.headQueue = append([]mockFaultAction{faultNone}, mode.headFaults...) // first Head is new-stream check

			targetID := mockTargetID(t, srv, "crc-bucket", "logs", "prod-a")
			db, err := state.Open(t.TempDir(), targetID, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()

			cfg := ossConfig{
				Endpoint:        srv.URL,
				Bucket:          "crc-bucket",
				Prefix:          "logs",
				ClusterID:       "prod-a",
				AccessKeyID:     "ak",
				AccessKeySecret: "sk",
				WriterID:        db.WriterID(),
				TargetID:        targetID,
				MaxObjectBytes:  1 << 20,
				Timeout:         time.Second,
			}
			sink, err := newOSSSink(cfg, db)
			if err != nil {
				t.Fatal(err)
			}
			batch, resource := testOSSBatch()

			err = sink.Consume(context.Background(), batch)
			if len(mode.headFaults) > 0 {
				if err == nil || !api.IsRetryableError(err) {
					t.Fatalf("expected transient Head 503 error first, got err=%v", err)
				}
				err = sink.Consume(context.Background(), batch)
			}
			if err == nil || api.IsRetryableError(err) || !strings.Contains(err.Error(), "CRC64") {
				t.Fatalf("expected permanent CRC64 mismatch error, got err=%v retryable=%v", err, api.IsRetryableError(err))
			}

			// Neither in-process Finalize nor a freshly restarted ossSink may certify the corrupted object.
			req := api.FinalizeRequest{
				FinalizeID:        identity.FinalizeID(batch.StreamRef.ID, 1, targetID),
				TargetID:          targetID,
				StreamRef:         batch.StreamRef,
				Revision:          1,
				CoverageStartedAt: time.Date(2026, 7, 23, 9, 58, 0, 0, time.UTC),
				Resource:          resource,
				Metadata:          batch.Metadata,
				FinalizedAt:       time.Date(2026, 7, 23, 10, 5, 0, 0, time.UTC),
			}
			if err := sink.Finalize(context.Background(), req); err == nil || api.IsRetryableError(err) || !strings.Contains(err.Error(), "CRC64") {
				t.Fatalf("in-process Finalize certified corrupted object: err=%v", err)
			}
			restarted, err := newOSSSink(cfg, db)
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.Finalize(context.Background(), req); err == nil || api.IsRetryableError(err) || !strings.Contains(err.Error(), "CRC64") {
				t.Fatalf("restarted Finalize certified corrupted object: err=%v", err)
			}
			mock.mu.Lock()
			_, markerExists := mock.objects[markerKey("logs", resource, 1)]
			mock.mu.Unlock()
			if markerExists {
				t.Fatal("corrupted object was certified in a published marker")
			}
		})
	}
}

func TestMockOSSTransientHeadFailureAfterAmbiguousAppendZeroDuplication(t *testing.T) {
	mock, srv := newMockOSSServer(t, "dedup-bucket")
	sink, _, targetID := newMockedOSSSink(t, srv, "dedup-bucket", "logs", "prod-a", 1<<20)

	baseBatch, resource := testOSSBatch()
	var want []byte
	for idx := 0; idx < 5; idx++ {
		batch := baseBatch
		batch.Items = append([]api.BatchItem(nil), baseBatch.Items...)
		batch.Items[0].RecordID = fmt.Sprintf("rec-%d", idx)
		batch.Items[0].Record.Body = []byte(fmt.Sprintf("line-%d", idx))
		want = append(want, mustEncodeBatch(t, batch)...)

		mock.mu.Lock()
		mock.appendQueue = append(mock.appendQueue, faultAppendFailAfterWrite)
		if idx == 0 {
			// Initial getStream Head sees 404, then two transient 503s hit recovery and first retry.
			mock.headQueue = append(mock.headQueue, faultNone, faultHead503, faultHead503)
		} else {
			mock.headQueue = append(mock.headQueue, faultHead503, faultHead503)
		}
		mock.mu.Unlock()

		for attempt := 0; ; attempt++ {
			err := sink.Consume(context.Background(), batch)
			if err == nil {
				break
			}
			if !api.IsRetryableError(err) || attempt > 5 {
				t.Fatalf("batch %d attempt %d failed: %v", idx, attempt, err)
			}
		}
	}

	req := api.FinalizeRequest{
		FinalizeID:        identity.FinalizeID(baseBatch.StreamRef.ID, 1, targetID),
		TargetID:          targetID,
		StreamRef:         baseBatch.StreamRef,
		Revision:          1,
		CoverageStartedAt: time.Date(2026, 7, 23, 9, 58, 0, 0, time.UTC),
		Resource:          resource,
		Metadata:          baseBatch.Metadata,
		FinalizedAt:       time.Date(2026, 7, 23, 10, 5, 0, 0, time.UTC),
	}
	if err := sink.Finalize(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	got := mock.objects[objectKey("logs", resource, 0)].data
	if !bytes.Equal(got, want) {
		t.Fatalf("duplicate amplification detected:\ngot =%q\nwant=%q", got, want)
	}
	decoded, err := marker.Decode(mock.objects[markerKey("logs", resource, 1)].data)
	if err != nil || len(decoded.Objects) != 1 || decoded.Objects[0].Size != int64(len(want)) {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
}

func TestMockOSSBuggifyDeterministicFaultSimulation(t *testing.T) {
	for seed := uint64(1); seed <= 50; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		mock, srv := newMockOSSServer(t, "dst-bucket")
		mock.decideFault = func(op string) mockFaultAction {
			switch op {
			case "append":
				roll := rng.IntN(100)
				switch {
				case roll < 15:
					return faultAppendFailBeforeWrite
				case roll < 30:
					return faultAppendCorruptWire
				case roll < 50:
					return faultAppendFailAfterWrite
				default:
					return faultNone
				}
			case "head":
				if rng.IntN(100) < 12 {
					return faultHead503
				}
				return faultNone
			case "put-marker":
				if rng.IntN(100) < 35 {
					return faultPutMarkerFailAfterWrite
				}
				return faultNone
			default:
				return faultNone
			}
		}

		// Create sink with faults paused during initial constructor Preflight, or retry constructor if needed.
		targetID := mockTargetID(t, srv, "dst-bucket", "logs", "prod")
		db, err := state.Open(t.TempDir(), targetID, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		sink, err := newOSSSink(ossConfig{
			Endpoint:        srv.URL,
			Bucket:          "dst-bucket",
			Prefix:          "logs",
			ClusterID:       "prod",
			AccessKeyID:     "ak",
			AccessKeySecret: "sk",
			WriterID:        db.WriterID(),
			TargetID:        targetID,
			MaxObjectBytes:  96,
			Timeout:         2 * time.Second,
		}, db)
		if err != nil {
			_ = db.Close()
			t.Fatalf("seed=%d newOSSSink: %v", seed, err)
		}

		useVM := seed%2 == 1
		var (
			streamRef api.StreamRef
			resource  api.Resource
			meta      api.StreamMetadata
			format    streamformat.Format
			wantBytes []byte
		)
		if useVM {
			uid := fmt.Sprintf("vm-uid-%d", seed)
			streamRef = api.StreamRef{ID: "vm-console/" + uid, Kind: api.RecordKindVMConsole}
			resource = api.Resource{SandboxID: "sb-vm", ClusterName: "prod", Namespace: "ns", NodeName: "node-1"}
			meta = api.StreamMetadata{"sandbox-uid": uid}
			format, _ = streamformat.Lookup(api.RecordKindVMConsole)
		} else {
			uid := fmt.Sprintf("pod-uid-%d", seed)
			streamRef = api.StreamRef{ID: "container-logs/" + uid + "/app", Kind: api.RecordKindContainerLog}
			resource = api.Resource{SandboxID: "sb-pod", ClusterName: "prod", Namespace: "ns", PodName: "pod", PodUID: uid, NodeName: "node-1", Container: "app"}
			meta = api.StreamMetadata{streamformat.ContainerLogDirectoryMetadata: "/var/log/pods/ns_pod_" + uid + "/app"}
			format, _ = streamformat.Lookup(api.RecordKindContainerLog)
		}

		batchCount := 6 + rng.IntN(6)
		for bIdx := 0; bIdx < batchCount; bIdx++ {
			payload := []byte(fmt.Sprintf("seed=%d-batch=%d-payload=%08x", seed, bIdx, rng.Uint32()))
			var batch api.Batch
			if useVM {
				batch = api.Batch{
					StreamRef: streamRef,
					Metadata:  meta,
					Items: []api.BatchItem{{
						RecordID: fmt.Sprintf("r-%d", bIdx),
						Record:   api.Record{Kind: api.RecordKindVMConsole, Body: append(payload, '\n'), Resource: resource},
					}},
				}
			} else {
				batch = api.Batch{
					StreamRef: streamRef,
					Metadata:  meta,
					Items: []api.BatchItem{{
						RecordID: fmt.Sprintf("r-%d", bIdx),
						Record: api.Record{
							Kind:       api.RecordKindContainerLog,
							Timestamp:  time.Date(2026, 7, 23, 10, 0, bIdx, 0, time.UTC),
							Body:       payload,
							Resource:   resource,
							Attributes: map[string]string{"stream": "stdout"},
						},
					}},
				}
			}
			wantBytes = append(wantBytes, mustEncodeBatch(t, batch)...)

			for attempts := 0; ; attempts++ {
				err := sink.Consume(context.Background(), batch)
				if err == nil {
					break
				}
				if !api.IsRetryableError(err) || attempts > 40 {
					_ = db.Close()
					t.Fatalf("seed=%d batch=%d attempts=%d Consume failed: %v", seed, bIdx, attempts, err)
				}
			}
		}

		req := api.FinalizeRequest{
			FinalizeID:        identity.FinalizeID(streamRef.ID, 1, targetID),
			TargetID:          targetID,
			StreamRef:         streamRef,
			Revision:          1,
			CoverageStartedAt: time.Date(2026, 7, 23, 9, 58, 0, 0, time.UTC),
			Resource:          resource,
			Metadata:          meta,
			FinalizedAt:       time.Date(2026, 7, 23, 10, 5, 0, 0, time.UTC),
		}
		for attempts := 0; ; attempts++ {
			err := sink.Finalize(context.Background(), req)
			if err == nil {
				break
			}
			if !api.IsRetryableError(err) || attempts > 200 {
				_ = db.Close()
				t.Fatalf("seed=%d Finalize attempts=%d failed: %v", seed, attempts, err)
			}
		}

		mKey, err := finalizationKey(format, "logs", streamRef, resource, meta, 1)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		mock.mu.Lock()
		mRaw := mock.objects[mKey].data
		decoded, err := marker.Decode(mRaw)
		if err != nil {
			mock.mu.Unlock()
			_ = db.Close()
			t.Fatalf("seed=%d marker.Decode: %v", seed, err)
		}
		var gotBytes []byte
		for idx, obj := range decoded.Objects {
			stored, ok := mock.objects[obj.Key]
			if !ok {
				mock.mu.Unlock()
				_ = db.Close()
				t.Fatalf("seed=%d missing object %q", seed, obj.Key)
			}
			wantCRC := strconv.FormatUint(crc64.Checksum(stored.data, ecmaTable), 10)
			if obj.Generation != uint64(idx) || obj.Size != int64(len(stored.data)) || obj.CRC64 != wantCRC {
				mock.mu.Unlock()
				_ = db.Close()
				t.Fatalf("seed=%d object[%d]=%+v storedSize=%d storedCRC=%s", seed, idx, obj, len(stored.data), wantCRC)
			}
			gotBytes = append(gotBytes, stored.data...)
		}
		mock.mu.Unlock()
		_ = db.Close()

		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("seed=%d output mismatch: got %d bytes, want %d bytes\ngot =%q\nwant=%q", seed, len(gotBytes), len(wantBytes), gotBytes, wantBytes)
		}
	}
}
