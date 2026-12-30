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

package log

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSanitizeCommandMasksEnvAssignments(t *testing.T) {
	tests := []struct {
		name string
		cmd  string
		want string
	}{
		{"bare name", `API_KEY=sk-live python app.py`, `API_KEY=**** python app.py`},
		{"postgres password", `PGPASSWORD=pw psql -U app`, `PGPASSWORD=**** psql -U app`},
		{"mysql password", `docker run -e MYSQL_PWD=pw mysql`, `docker run -e MYSQL_PWD=**** mysql`},
		{"lowercase database passwords", `pgpassword = "p g" mysql_pwd = 'm y'`, `pgpassword=**** mysql_pwd=****`},
		{"listed cloud name", `AWS_SECRET_ACCESS_KEY=abc aws s3 ls`, `AWS_SECRET_ACCESS_KEY=**** aws s3 ls`},
		{"prefixed api key", `OPENAI_API_KEY=sk-live python app.py`, `OPENAI_API_KEY=**** python app.py`},
		{"prefixed token", `GITHUB_TOKEN=ghp_live gh pr list`, `GITHUB_TOKEN=**** gh pr list`},
		{"several prefix words", `docker run -e MYSQL_ROOT_PASSWORD=pw mysql`, `docker run -e MYSQL_ROOT_PASSWORD=**** mysql`},
		{"prefixed listed cloud name", `TF_VAR_AWS_SECRET_ACCESS_KEY=abc terraform plan`, `TF_VAR_AWS_SECRET_ACCESS_KEY=**** terraform plan`},
		{"prefixed azure storage key", `TF_VAR_AZURE_STORAGE_KEY=abc terraform plan`, `TF_VAR_AZURE_STORAGE_KEY=**** terraform plan`},
		{"prefixed gcp credentials", `TF_VAR_GCP_CREDENTIALS=/tmp/sa.json terraform plan`, `TF_VAR_GCP_CREDENTIALS=**** terraform plan`},
		{"prefixed google application credentials", `TF_VAR_GOOGLE_APPLICATION_CREDENTIALS=/tmp/sa.json run`, `TF_VAR_GOOGLE_APPLICATION_CREDENTIALS=**** run`},
		{"leading underscore and digits", `_S3_2_SECRET=abc run`, `_S3_2_SECRET=**** run`},
		{"double leading underscore and mixed case prefix", `__API_KEY=abc foo_API_KEY=def run`, `__API_KEY=**** foo_API_KEY=**** run`},
		{"double-quoted value", `export ANTHROPIC_API_KEY="sk ant" && run`, `export ANTHROPIC_API_KEY=**** && run`},
		{"single-quoted value", `export DB_PASSWORD='p w' && run`, `export DB_PASSWORD=**** && run`},
		{"prefixed name before a spaced assignment", `python -c 'X_TOKEN=get();SECRET = "abc"'`, `python -c 'X_TOKEN=****`},
		{"interacts cleanly with bearer and aws key rules", `OPENAI_API_KEY=sk-live Authorization: Bearer tok123 AKIA1234567890ABCDEF`, `OPENAI_API_KEY=**** Authorization: Bearer **** AKIA****`},
		{"several assignments", "HF_TOKEN=a\nexport SLACK_CLIENT_SECRET=b\nrun", "HF_TOKEN=****\nexport SLACK_CLIENT_SECRET=****\nrun"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, SanitizeCommand(tt.cmd))
		})
	}
}

func TestSanitizeCommandKeepsOtherAssignments(t *testing.T) {
	for _, cmd := range []string{
		`MAX_TOKENS=512 python app.py`,
		`TOKENIZERS_PARALLELISM=false python app.py`,
		`GITHUB_TOKEN_FILE=/run/secrets/gh run`,
		`MY_PGPASSWORD_PATH=/tmp/pgpass MYSQL_PWD_FILE=/tmp/mysql run`,
		`APP_PGPASSWORD=abc APP_MYSQL_PWD=def run`,
		`MYTOKEN=abc run`,
		`echo "$OPENAI_API_KEY"`,
	} {
		t.Run(cmd, func(t *testing.T) {
			require.Equal(t, cmd, SanitizeCommand(cmd))
		})
	}
}
