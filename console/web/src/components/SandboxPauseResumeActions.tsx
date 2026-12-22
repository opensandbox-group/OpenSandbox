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

import { Button, Modal } from 'antd';
import type { ButtonProps } from 'antd';

import './SandboxPauseResumeActions.css';

type SandboxPauseResumeActionsProps = {
  state?: string;
  busy?: boolean;
  /** `button` 在详情里始终展示两个操作；`link` 在列表里只展示当前可执行的那一个。 */
  variant: 'button' | 'link';
  onPause: () => Promise<void>;
  onResume: () => Promise<void>;
};

function confirmAction(
  title: string,
  content: string,
  okText: string,
  okColor: ButtonProps['color'],
  action: () => Promise<void>,
) {
  Modal.confirm({
    title,
    content,
    okText,
    cancelText: '取消',
    okButtonProps: { color: okColor, variant: 'solid' },
    onOk: () => action(),
  });
}

export function SandboxPauseResumeActions({
  state,
  busy = false,
  variant,
  onPause,
  onResume,
}: SandboxPauseResumeActionsProps) {
  const canPause = state === 'Running' && !busy;
  const canResume = state === 'Paused' && !busy;

  const pause = () =>
    confirmAction(
      '暂停这个沙箱？',
      '暂停会保留当前状态，计算会停住，之后可以恢复。',
      '暂停',
      'cyan',
      onPause,
    );
  const resume = () =>
    confirmAction(
      '恢复这个沙箱？',
      '从暂停状态继续运行。状态会经过 Resuming，完成后变为 Running。',
      '恢复',
      'green',
      onResume,
    );

  const link = variant === 'link';

  if (link) {
    if (state === 'Running' || state === 'Pausing') {
      return (
        <Button
          className="sandbox-action sandbox-action--pause"
          color="cyan"
          variant="link"
          size="small"
          style={{ padding: 0 }}
          disabled={!canPause}
          loading={busy && state === 'Running'}
          onClick={pause}
        >
          {state === 'Pausing' ? '暂停中' : '暂停'}
        </Button>
      );
    }
    if (state === 'Paused' || state === 'Resuming') {
      return (
        <Button
          className="sandbox-action sandbox-action--resume"
          color="green"
          variant="link"
          size="small"
          style={{ padding: 0 }}
          disabled={!canResume}
          loading={busy && state === 'Paused'}
          onClick={resume}
        >
          {state === 'Resuming' ? '恢复中' : '恢复'}
        </Button>
      );
    }
    return null;
  }

  return (
    <>
      <Button
        className="sandbox-action sandbox-action--pause"
        color="cyan"
        variant="outlined"
        disabled={!canPause}
        loading={busy && state === 'Running'}
        onClick={pause}
      >
        暂停
      </Button>
      <Button
        className="sandbox-action sandbox-action--resume"
        color="green"
        variant="outlined"
        disabled={!canResume}
        loading={busy && state === 'Paused'}
        onClick={resume}
      >
        恢复
      </Button>
    </>
  );
}
