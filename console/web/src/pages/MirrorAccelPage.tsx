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

import { Alert, Card, Space, Typography } from 'antd';

import { useI18n } from '../i18n';
import { mirrorAccelUrls } from '../utils/mirrorAccelConfig';

type MirrorRowProps = {
  title: string;
  url: string;
  hints: readonly string[];
};

function MirrorRow({ title, url, hints }: MirrorRowProps) {
  return (
    <div>
      <Typography.Text strong>{title}</Typography.Text>
      <div style={{ marginTop: 8 }}>
        <Typography.Text copyable={{ text: url }} style={{ fontSize: 13, wordBreak: 'break-all' }}>
          {url}
        </Typography.Text>
      </div>
      <Typography.Text type="secondary" style={{ display: 'block', marginTop: 12, fontSize: 13 }}>
        Example commands (copy on the right):
      </Typography.Text>
      <Space direction="vertical" size={4} style={{ width: '100%', marginTop: 6 }}>
        {hints.map((command) => (
          <Typography.Text
            key={command}
            copyable={{ text: command }}
            code
            style={{ fontSize: 13, wordBreak: 'break-all' }}
          >
            {command}
          </Typography.Text>
        ))}
      </Space>
    </div>
  );
}

export function MirrorAccelPage() {
  const { t } = useI18n();
  const urls = mirrorAccelUrls();

  if (!urls) {
    return (
      <Alert
        type="info"
        showIcon
        message={t('nav.mirrorAccel')}
        description={t('mirrorAccel.notConfigured')}
      />
    );
  }

  const pipHints = urls.pip
    ? [`pip install -i ${urls.pip} requests`, `export PIP_INDEX_URL=${urls.pip}`]
    : [];
  const npmHints = urls.npm
    ? [`npm install --registry=${urls.npm} lodash`, `npm config set registry ${urls.npm}`]
    : [];

  return (
    <div>
      <Typography.Title level={4} style={{ marginTop: 0 }}>
        {t('nav.mirrorAccel')}
      </Typography.Title>
      <Typography.Paragraph type="secondary">{t('mirrorAccel.description')}</Typography.Paragraph>

      <Card size="small">
        <Space direction="vertical" size={24} style={{ width: '100%' }}>
          {urls.pip ? <MirrorRow title="PyPI (pip)" url={urls.pip} hints={pipHints} /> : null}
          {urls.npm ? <MirrorRow title="npm registry" url={urls.npm} hints={npmHints} /> : null}
        </Space>
      </Card>
    </div>
  );
}