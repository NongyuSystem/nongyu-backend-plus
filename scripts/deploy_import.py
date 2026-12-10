#!/usr/bin/env python3
"""通过 SSH（paramiko）把二课历史数据导入服务器容器内的 PostgreSQL。

## 为什么必须走 SSH

生产 compose（deploy/docker-compose.prod.yml）**只暴露 3000:8080**，
没有映射 5432。所以外部无法直连数据库，只能 SSH 进服务器再进容器。

## 流程

  1. SSH 检查容器与 feed_items 表是否存在
  2. SFTP 上传 CSV 与导入 SQL 到 /tmp
  3. docker cp 进容器 → 容器内 psql 执行 COPY + upsert
  4. 校验结果并清理临时文件

## 用法

    SSH_PASS='...' python scripts/deploy_import.py
    SSH_PASS='...' python scripts/deploy_import.py --dry-run

密码只从环境变量或参数读，不写文件、不进 git。
"""
import argparse
import io
import os
import sys

try:
    import paramiko
except ImportError:
    print('需要 paramiko: pip install paramiko')
    sys.exit(2)

HOST = '103.236.88.53'
PORT = 44400
USER = 'root'
PG_CONTAINER = 'nongyu-postgres'
PG_USER = 'nongyu'
PG_DB = 'nongyu'

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HERE)
CSV_LOCAL = os.path.join(os.path.dirname(os.path.dirname(REPO)), '.gotmp',
                         'secondclass_feed.csv')

IMPORT_SQL = r"""
\set ON_ERROR_STOP on
DROP TABLE IF EXISTS feed_import_tmp;
CREATE UNLOGGED TABLE feed_import_tmp (
    source_type text, source_id bigint, title text, summary text,
    cover_url text, feed_at timestamptz, pinned boolean,
    expires_at timestamptz, search_text text, payload jsonb,
    created_at timestamptz, updated_at timestamptz,
    deleted_at timestamptz, signup_end_at timestamptz);
\copy feed_import_tmp FROM '/tmp/secondclass_feed.csv' WITH (FORMAT csv, HEADER true)
INSERT INTO feed_items (
    source_type, source_id, title, summary, cover_url, feed_at, pinned,
    expires_at, search_text, payload, created_at, updated_at,
    deleted_at, signup_end_at)
SELECT source_type, source_id, title, summary, cover_url, feed_at, pinned,
    expires_at, search_text, payload, created_at, updated_at,
    deleted_at, signup_end_at
FROM feed_import_tmp
ON CONFLICT (source_type, source_id) DO UPDATE SET
    title = EXCLUDED.title, summary = EXCLUDED.summary,
    cover_url = EXCLUDED.cover_url, feed_at = EXCLUDED.feed_at,
    pinned = EXCLUDED.pinned, expires_at = EXCLUDED.expires_at,
    signup_end_at = EXCLUDED.signup_end_at,
    search_text = EXCLUDED.search_text, payload = EXCLUDED.payload,
    updated_at = EXCLUDED.updated_at;
DROP TABLE feed_import_tmp;
SELECT 'imported=' || count(*) FROM feed_items WHERE source_type='secondclass_post';
SELECT 'span=' || min(feed_at)::date || ' ~ ' || max(feed_at)::date
    FROM feed_items WHERE source_type='secondclass_post';
"""


def run(ssh, cmd, timeout=300, label=None):
    """执行远端命令，返回 (exit_code, stdout, stderr)。"""
    if label:
        print('  $ %s' % label)
    stdin, stdout, stderr = ssh.exec_command(cmd, timeout=timeout)
    out = stdout.read().decode('utf-8', errors='replace')
    err = stderr.read().decode('utf-8', errors='replace')
    code = stdout.channel.recv_exit_status()
    return code, out, err


def main():
    ap = argparse.ArgumentParser(description='SSH 导库到服务器')
    ap.add_argument('--ssh-password', default=os.environ.get('SSH_PASS', ''))
    ap.add_argument('--dry-run', action='store_true', help='只检查，不导入')
    ap.add_argument('--csv', default=CSV_LOCAL)
    args = ap.parse_args()

    if not args.ssh_password:
        print('错误：缺少 SSH 密码（--ssh-password 或 SSH_PASS）')
        return 2
    if not os.path.exists(args.csv):
        print('错误：找不到 CSV %s' % args.csv)
        return 2

    size_mb = os.path.getsize(args.csv) / 1024 / 1024
    print('CSV: %s (%.2f MB)' % (args.csv, size_mb))

    ssh = paramiko.SSHClient()
    ssh.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    print('\n[1/6] 连接 %s@%s:%d' % (USER, HOST, PORT))
    try:
        ssh.connect(HOST, port=PORT, username=USER,
                    password=args.ssh_password, timeout=20,
                    allow_agent=False, look_for_keys=False)
    except Exception as e:
        print('❌ 连接失败: %s' % e)
        return 1
    print('连接成功')

    try:
        # 2) 容器状态
        print('\n[2/6] 检查容器')
        code, out, err = run(ssh,
                             "docker ps --format '{{.Names}}\t{{.Status}}' | grep nongyu || true",
                             label='docker ps | grep nongyu')
        print('  ' + out.strip().replace('\n', '\n  '))
        if PG_CONTAINER not in out:
            print('❌ 找不到容器 %s' % PG_CONTAINER)
            return 1

        # 3) 表是否存在
        print('\n[3/6] 检查 feed_items 表')
        code, out, err = run(
            ssh,
            "docker exec %s psql -U %s -d %s -tAc "
            "\"select to_regclass('public.feed_items') is not null\""
            % (PG_CONTAINER, PG_USER, PG_DB))
        exists = out.strip() == 't'
        print('  feed_items 存在: %s' % exists)
        if not exists:
            print('\n❌ 远端还没有 feed_items 表。')
            print('   说明服务器跑的是旧版本，需要先部署新版本')
            print('   （启动时迁移 0020~0022 会自动建表），再回来导库。')
            # 顺带看下远端现有表，帮助判断版本
            code, out2, _ = run(
                ssh, "docker exec %s psql -U %s -d %s -tAc "
                     "\"select count(*) from information_schema.tables "
                     "where table_schema='public'\"" % (PG_CONTAINER, PG_USER, PG_DB))
            print('   远端 public schema 表数: %s' % out2.strip())
            return 1

        code, out, err = run(
            ssh, "docker exec %s psql -U %s -d %s -tAc "
                 "\"select count(*) from feed_items\"" % (PG_CONTAINER, PG_USER, PG_DB))
        print('  远端现有 feed_items 总数: %s' % out.strip())

        code, out, err = run(
            ssh, "docker exec %s psql -U %s -d %s -tAc "
                 "\"select count(*) from feed_items where source_type='secondclass_post'\""
                 % (PG_CONTAINER, PG_USER, PG_DB))
        print('  其中二课数据: %s' % out.strip())

        if args.dry_run:
            print('\n--dry-run，不导入')
            return 0

        # 4) 上传
        print('\n[4/6] 上传 CSV 与 SQL')
        sftp = ssh.open_sftp()
        sftp.put(args.csv, '/tmp/secondclass_feed.csv')
        print('  CSV 上传完成')
        with sftp.file('/tmp/import_secondclass.sql', 'w') as f:
            f.write(IMPORT_SQL)
        print('  SQL 上传完成')
        sftp.close()

        # 5) 导入
        print('\n[5/6] 导入（docker cp → COPY → upsert）')
        for step, label in [
            ('docker cp /tmp/secondclass_feed.csv %s:/tmp/' % PG_CONTAINER,
             'docker cp CSV'),
            ('docker cp /tmp/import_secondclass.sql %s:/tmp/' % PG_CONTAINER,
             'docker cp SQL'),
        ]:
            code, out, err = run(ssh, step, label=label)
            if code != 0:
                print('  ❌ %s 失败: %s' % (label, err[:300]))
                return 1

        code, out, err = run(
            ssh,
            'docker exec %s psql -U %s -d %s -f /tmp/import_secondclass.sql'
            % (PG_CONTAINER, PG_USER, PG_DB),
            timeout=600, label='psql -f import_secondclass.sql')
        print(out.strip()[-1200:] if out else '')
        if code != 0:
            print('  ❌ 导入失败: %s' % err[:600])
            return 1

        # 6) 清理
        print('\n[6/6] 清理临时文件')
        run(ssh, 'rm -f /tmp/secondclass_feed.csv /tmp/import_secondclass.sql')
        run(ssh, 'docker exec %s rm -f /tmp/secondclass_feed.csv '
                 '/tmp/import_secondclass.sql || true' % PG_CONTAINER)
        print('  清理完成')

        print('\n✅ 导库结束')
        return 0
    finally:
        ssh.close()


if __name__ == '__main__':
    sys.exit(main())
