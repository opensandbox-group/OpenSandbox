# Copyright (c) 2026 Huawei Technologies Co., Ltd.
# openFuyao is licensed under Mulan PSL v2.
# You can use this software according to the terms and conditions of the Mulan PSL v2.
# You may obtain a copy of Mulan PSL v2 at:
#          http://license.coscl.org.cn/MulanPSL2
# THIS SOFTWARE IS PROVIDED ON AN "AS IS" BASIS, WITHOUT WARRANTIES OF ANY KIND,
# EITHER EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO NON-INFRINGEMENT,
# MERCHANTABILITY OR FIT FOR A PARTICULAR PURPOSE.
# See the Mulan PSL v2 for more details.

from opensandbox_server.cli import _build_parser


def test_migrate_db_subcommand_uses_top_level_config():
    args = _build_parser().parse_args(
        ["--config", "/etc/opensandbox/config.toml", "migrate-db"]
    )

    assert args.command == "migrate-db"
    assert args.config == "/etc/opensandbox/config.toml"


def test_verify_db_subcommand_uses_top_level_config():
    args = _build_parser().parse_args(
        ["--config", "/etc/opensandbox/config.toml", "verify-db"]
    )

    assert args.command == "verify-db"
    assert args.config == "/etc/opensandbox/config.toml"
