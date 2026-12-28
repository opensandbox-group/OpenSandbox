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

import { FilterOutlined } from '@ant-design/icons';
import { Button, Empty, Popover, Space, Tag } from 'antd';
import type { ColumnType } from 'antd/es/table';
import type { FilterDropdownProps } from 'antd/es/table/interface';

import { labelTagColor } from '../utils/semanticTheme';
import {
  aggregateLabelCounts,
  metadataMatchesLabelQuery,
  type LabelCount,
} from '../utils/sandboxLabels';
import { consoleTagTableCellProps } from './SemanticTags';
import './SemanticTags.css';

type LabelRecord = { metadata?: Record<string, string> };

const VISIBLE_LABEL_COUNT = 3;

function LabelTag({ labelKey, value }: { labelKey: string; value: string }) {
  return (
    <Tag
      color={labelTagColor(labelKey)}
      className="console-semantic-tag console-label-tag"
      title={`${labelKey}=${value}`}
    >
      <span className="console-label-tag-key">{labelKey}</span>
      <span className="console-label-tag-eq">=</span>
      <span>{value}</span>
    </Tag>
  );
}

export function SandboxLabelTags({ metadata }: { metadata?: Record<string, string> }) {
  const entries = Object.entries(metadata ?? {}).filter(([key, value]) => key && value != null && value !== '');
  if (!entries.length) return <>—</>;
  const visible = entries.slice(0, VISIBLE_LABEL_COUNT);
  const hiddenCount = entries.length - visible.length;
  return (
    <Space size={[4, 4]} wrap>
      {visible.map(([key, value]) => (
        <LabelTag key={key} labelKey={key} value={value} />
      ))}
      {hiddenCount > 0 && (
        <Popover
          trigger="click"
          title="全部标签"
          content={
            <Space size={[4, 4]} wrap style={{ maxWidth: 420 }}>
              {entries.map(([key, value]) => (
                <LabelTag key={key} labelKey={key} value={value} />
              ))}
            </Space>
          }
        >
          <Tag className="console-label-more">显示更多 +{hiddenCount}</Tag>
        </Popover>
      )}
    </Space>
  );
}

function LabelFilterDropdown({
  setSelectedKeys,
  selectedKeys,
  confirm,
  clearFilters,
  options,
  countHint,
}: FilterDropdownProps & { options: LabelCount[]; countHint?: string }) {
  const value = selectedKeys[0] != null ? String(selectedKeys[0]) : '';
  return (
    <div className="console-label-filter" onKeyDown={(event) => event.stopPropagation()}>
      {options.length === 0 ? (
        <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="当前列表没有标签" />
      ) : (
        <div className="console-label-filter-list" role="listbox" aria-label="标签">
          {options.map((item) => {
            const pair = `${item.key}=${item.value}`;
            const selected = value === pair;
            return (
              <button
                key={pair}
                type="button"
                role="option"
                aria-selected={selected}
                className={
                  selected ? 'console-label-filter-option is-selected' : 'console-label-filter-option'
                }
                onClick={() => {
                  setSelectedKeys([pair]);
                  confirm();
                }}
              >
                <LabelTag labelKey={item.key} value={item.value} />
                <span className="console-label-filter-count">{item.count}</span>
              </button>
            );
          })}
        </div>
      )}
      {countHint ? <div className="console-label-filter-hint">{countHint}</div> : null}
      <Button
        size="small"
        disabled={!value}
        onClick={() => {
          clearFilters?.();
          confirm({ closeDropdown: true });
        }}
      >
        重置
      </Button>
    </div>
  );
}

export function sandboxLabelsColumn<T extends LabelRecord>(options?: {
  filteredValue?: string;
  records?: readonly T[];
  labelCounts?: LabelCount[];
  countHint?: string;
}): ColumnType<T> {
  const controlled = options != null && 'filteredValue' in options;
  const counts = options?.labelCounts ?? aggregateLabelCounts(options?.records ?? []);
  return {
    title: '标签',
    key: 'labels',
    width: 220,
    onCell: () => consoleTagTableCellProps,
    filterDropdown: (props) => (
      <LabelFilterDropdown {...props} options={counts} countHint={options?.countHint} />
    ),
    filterIcon: (filtered) => <FilterOutlined style={{ color: filtered ? '#1677ff' : undefined }} />,
    ...(controlled
      ? { filteredValue: options.filteredValue ? [options.filteredValue] : null }
      : {
          onFilter: (value, record) => metadataMatchesLabelQuery(record.metadata, String(value ?? '')),
        }),
    render: (_, record) => <SandboxLabelTags metadata={record.metadata} />,
  };
}
