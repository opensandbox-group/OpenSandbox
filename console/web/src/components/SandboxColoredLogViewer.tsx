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

import { LazyLog, ScrollFollow } from '@melloware/react-logviewer';
import { Input, Typography } from 'antd';
import { useCallback, useLayoutEffect, useMemo, useRef, useState, type PointerEvent as ReactPointerEvent, type ReactNode } from 'react';

import { enrichLogTextForDisplay } from '../utils/enrichLogText';
import { filterLogByKeyword } from '../utils/filterLogText';

import './SandboxColoredLogViewer.css';

type Props = {
  content: string;
  maxHeight?: number;
  /** 刷新后强制 remount，避免 LazyLog 缓存旧文本 */
  contentKey?: string;
  /** 内容更新或刷新后滚到最新日志；用户上滚阅读时会暂停跟随 */
  followTail?: boolean;
  /** 放在搜索框同一行、搜索按钮之后 */
  toolbar?: ReactNode;
};

const MIN_LOG_HEIGHT = 240;

const LOG_VIEWER_STYLE = {
  backgroundColor: '#1e1e1e',
  borderRadius: 6,
  fontSize: 12,
  fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
} as const;

export function SandboxColoredLogViewer({
  content,
  maxHeight = 640,
  contentKey,
  followTail = true,
  toolbar,
}: Props) {
  const rootRef = useRef<HTMLDivElement>(null);
  const [keyword, setKeyword] = useState('');
  const [appliedKeyword, setAppliedKeyword] = useState('');
  const [height, setHeight] = useState(maxHeight);
  const filtered = useMemo(
    () => filterLogByKeyword(content, appliedKeyword),
    [appliedKeyword, content],
  );
  const searching = appliedKeyword.trim().length > 0;
  const text = useMemo(() => enrichLogTextForDisplay(filtered.text), [filtered.text]);
  const scrollEpoch = `${contentKey ?? ''}:${appliedKeyword}:${text.length}`;
  const pinTail = followTail && !searching;

  const scrollToLogBottom = useCallback(() => {
    const root = rootRef.current;
    if (!root) return;
    root.querySelectorAll<HTMLElement>('.react-lazylog').forEach((el) => {
      el.scrollTop = el.scrollHeight;
    });
  }, []);

  useLayoutEffect(() => {
    if (!pinTail) return;
    scrollToLogBottom();
    const t1 = window.setTimeout(scrollToLogBottom, 0);
    const t2 = window.setTimeout(scrollToLogBottom, 120);
    return () => {
      window.clearTimeout(t1);
      window.clearTimeout(t2);
    };
  }, [pinTail, scrollEpoch, text, scrollToLogBottom]);

  const onResizeStart = (event: ReactPointerEvent<HTMLDivElement>) => {
    event.preventDefault();
    const startY = event.clientY;
    const startHeight = height;
    const max = Math.max(MIN_LOG_HEIGHT, window.innerHeight - 120);
    const target = event.currentTarget;
    target.setPointerCapture(event.pointerId);
    const previousUserSelect = document.body.style.userSelect;
    document.body.style.userSelect = 'none';
    const move = (ev: PointerEvent) => {
      const next = Math.min(Math.max(startHeight + ev.clientY - startY, MIN_LOG_HEIGHT), max);
      setHeight(next);
    };
    const end = () => {
      document.body.style.userSelect = previousUserSelect;
      target.removeEventListener('pointermove', move);
      target.removeEventListener('pointerup', end);
      target.removeEventListener('pointercancel', end);
    };
    target.addEventListener('pointermove', move);
    target.addEventListener('pointerup', end);
    target.addEventListener('pointercancel', end);
  };

  const lazyLog = (follow?: boolean, onScroll?: (args: { scrollTop: number; clientHeight: number; scrollHeight: number }) => void) => (
    <LazyLog
      text={text}
      height={height}
      width="100%"
      selectableLines
      rowHeight={18}
      extraLines={pinTail ? 1 : 0}
      follow={pinTail ? follow : undefined}
      onScroll={pinTail ? onScroll : undefined}
      onLoad={pinTail ? scrollToLogBottom : undefined}
      style={LOG_VIEWER_STYLE}
      containerStyle={{ background: '#1e1e1e', borderRadius: '6px 6px 0 0', maxWidth: '100%' }}
    />
  );

  return (
    <div className="sandbox-log-viewer">
      <div className="sandbox-log-toolbar">
        <Input.Search
          allowClear
          placeholder="搜索关键字"
          value={keyword}
          onChange={(event) => {
            const value = event.target.value;
            setKeyword(value);
            if (!value.trim()) setAppliedKeyword('');
          }}
          onSearch={(value) => setAppliedKeyword(value.trim())}
        />
        {toolbar}
      </div>
      {searching && (
        <Typography.Paragraph type="secondary" style={{ marginBottom: 8 }}>
          {filtered.matched === 0
            ? '没有匹配的日志'
            : `匹配 ${filtered.matched} 行（共 ${filtered.total} 行）`}
        </Typography.Paragraph>
      )}
      {(!searching || filtered.matched > 0) && (
        <>
          <div ref={rootRef} style={{ height }}>
            {pinTail ? (
              <ScrollFollow
                key={scrollEpoch}
                startFollowing
                render={({ follow, onScroll }) => lazyLog(follow, onScroll)}
              />
            ) : (
              lazyLog()
            )}
          </div>
          <div
            className="sandbox-log-resize-handle"
            role="separator"
            aria-orientation="horizontal"
            aria-label="拖动调整日志高度"
            title="拖动调整高度"
            onPointerDown={onResizeStart}
          />
        </>
      )}
    </div>
  );
}
