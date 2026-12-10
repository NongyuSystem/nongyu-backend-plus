#!/usr/bin/env python3
"""把本地二课历史数据导入远端库。

## 为什么用脚本而不是一条 psql 命令

导入要处理三件事，一条命令做不到：
  1. **表可能还不存在**（远端没跑过新版本迁移）→ 需要先建表
  2. **id 冲突**：本地 feed_items.id 是自增，远端已有别的数据，
     直接 COPY 会撞主键 → 必须走 upsert（按 source_type+source_id）
  3. **幂等**：重复跑不应该产生重复数据

## 用法

    # 从环境变量读密码（推荐，避免密码进 shell 历史）
    REMOTE_DB_PASS='...' python scripts/import_to_remote.py

    # 或显式传
    python scripts/import_to_remote.py --password '...'

## 安全

密码只从参数/环境变量读，不写进任何文件、不进 git。
本脚本本身不含任何凭据。
"""

import argparse
import csv
import io
import json
import os
import subprocess
import sys

LOCAL_ENV = os.path.join(os.path.dirname(__file__), '..', '.env')
EXPORT_CSV = os.path.join(os.path.dirname(__file__), '..', '..', '..', '.gotmp',
                          'secondclass_feed.csv')

REMOTE_HOST = '103.236.88.53'
REMOTE_PORT = '5432'
REMOTE_DB = 'nongyu'
REMOTE_USER = 'nongyu'


def local_dsn():
    for line in open(LOCAL_ENV, encoding='utf-8'):
        if line.startswith('DATABASE_URL='):
            return line.split('=', 1)[1].strip()
    raise SystemExit('本地 .env 里没有 DATABASE_URL')


def psql(dsn, sql, extra_env=None, input_text=None):
    env = os.environ.copy()
    if extra_env:
        env.update(extra_env)
    r = subprocess.run(['psql', dsn, '-v', 'ON_ERROR_STOP=1', '-A', '-t'],
                       input=(input_text if input_text is not None else sql),
                       capture_output=True, text=True, encoding='utf-8', env=env)
    return r


def main():
    ap = argparse.ArgumentParser(description='导入二课历史数据到远端库')
    ap.add_argument('--password', default=os.environ.get('REMOTE_DB_PASS', ''),
                    help='远端库密码（默认读 REMOTE_DB_PASS 环境变量）')
    ap.add_argument('--dry-run', action='store_true', help='只检查连接与表状态，不写数据')
    ap.add_argument('--csv', default=EXPORT_CSV, help='导出的 CSV 路径')
    args = ap.parse_args()

    if not args.password:
        print('错误：缺少远端库密码。用 --password 或设置 REMOTE_DB_PASS。')
        return 2

    if not os.path.exists(args.csv):
        print('错误：找不到 CSV %s' % args.csv)
        print('先导出：psql <本地DSN> -c "\\copy (SELECT * FROM feed_items '
              "WHERE source_type='secondclass_post') TO '<path>' WITH (FORMAT csv, HEADER true)\"")
        return 2

    remote_dsn = ('host=%s port=%s dbname=%s user=%s connect_timeout=15'
                  % (REMOTE_HOST, REMOTE_PORT, REMOTE_DB, REMOTE_USER))
    env = {'PGPASSWORD': args.password}

    # 1) 连通性
    r = psql(remote_dsn, 'select 1', extra_env=env)
    if r.returncode != 0:
        print('连接远端失败：')
        print(r.stderr[:600])
        return 1
    print('远端连接成功')

    # 2) 表是否存在
    r = psql(remote_dsn,
             "select to_regclass('public.feed_items') is not null", extra_env=env)
    exists = r.stdout.strip() == 't'
    print('feed_items 存在: %s' % exists)

    if not exists:
        print('\n远端还没有 feed_items 表。')
        print('说明远端跑的是旧版本，需要先部署新版本（迁移会自动建表），')
        print('或者手工执行 migrations/0020~0022 三个 SQL。')
        if not args.dry_run:
            print('\n尝试用本地迁移文件建表...')
            mig_dir = os.path.join(os.path.dirname(__file__), '..', 'migrations')
            for name in ('0020_feed.sql', '0021_feed_signup.sql', '0022_feed_affinity.sql'):
                path = os.path.join(mig_dir, name)
                if not os.path.exists(path):
                    print('  跳过（文件不存在）: ' + name)
                    continue
                sql = open(path, encoding='utf-8').read()
                r = psql(remote_dsn, sql, extra_env=env)
                if r.returncode != 0:
                    # 已存在等错误可以容忍，其余报出来
                    if 'already exists' in r.stderr or 'does not exist' in r.stderr:
                        print('  %s: 部分对象已存在（可忽略）' % name)
                    else:
                        print('  %s 失败: %s' % (name, r.stderr[:300]))
                        return 1
                else:
                    print('  %s 执行成功' % name)
        else:
            return 0

    # 3) 统计与导入
    rows = list(csv.DictReader(open(args.csv, encoding='utf-8')))
    print('CSV 记录数: %d' % len(rows))

    r = psql(remote_dsn, "select count(*) from feed_items", extra_env=env)
    print('远端现有 feed_items 总数: %s' % r.stdout.strip())

    if args.dry_run:
        print('\n--dry-run，不写数据')
        return 0

    # 用临时表 + upsert 保证幂等且不撞主键
    #
    # 为什么不直接 COPY 到 feed_items：本地 id 是自增，远端已有其它源
    # 的数据占了这些 id，直接 COPY 会主键冲突。
    print('\n开始导入（临时表 + upsert）...')
    tmp = 'feed_import_tmp'
    stmts = [
        'DROP TABLE IF EXISTS %s' % tmp,
        # 临时表结构与 feed_items 一致但不带 id（id 由远端自增）
        """CREATE UNLOGGED TABLE %s (
            source_type text, source_id bigint, title text, summary text,
            cover_url text, feed_at timestamptz, pinned boolean,
            expires_at timestamptz, search_text text, payload jsonb,
            created_at timestamptz, updated_at timestamptz,
            deleted_at timestamptz, signup_end_at timestamptz)""" % tmp,
    ]
    for s in stmts:
        r = psql(remote_dsn, s, extra_env=env)
        if r.returncode != 0:
            print('建临时表失败: %s' % r.stderr[:400])
            return 1

    # 生成 COPY 输入（只取目标列，跳过本地 id）
    buf = io.StringIO()
    cols = ['source_type', 'source_id', 'title', 'summary', 'cover_url',
            'feed_at', 'pinned', 'expires_at', 'search_text', 'payload',
            'created_at', 'updated_at', 'deleted_at', 'signup_end_at']
    w = csv.writer(buf, quoting=csv.QUOTE_MINIMAL)
    for row in rows:
        w.writerow([row.get(c, '') for c in cols])

    copy_sql = ("COPY %s (%s) FROM STDIN WITH (FORMAT csv)"
                % (tmp, ', '.join(cols)))
    r = psql(remote_dsn, copy_sql, extra_env=env, input_text=copy_sql + '\n' + buf.getvalue() + '\n\\.\n')
    if r.returncode != 0:
        print('COPY 到临时表失败: %s' % r.stderr[:600])
        return 1
    print('临时表写入完成')

    # upsert 到正式表
    upsert = """
INSERT INTO feed_items (%s)
SELECT %s FROM %s
ON CONFLICT (source_type, source_id) DO UPDATE SET
    title = EXCLUDED.title, summary = EXCLUDED.summary,
    cover_url = EXCLUDED.cover_url, feed_at = EXCLUDED.feed_at,
    pinned = EXCLUDED.pinned, expires_at = EXCLUDED.expires_at,
    signup_end_at = EXCLUDED.signup_end_at,
    search_text = EXCLUDED.search_text, payload = EXCLUDED.payload,
    updated_at = EXCLUDED.updated_at
""" % (', '.join(cols), ', '.join(cols), tmp)
    r = psql(remote_dsn, upsert, extra_env=env)
    if r.returncode != 0:
        print('upsert 失败: %s' % r.stderr[:600])
        return 1
    print('upsert 完成')

    psql(remote_dsn, 'DROP TABLE IF EXISTS %s' % tmp, extra_env=env)

    # 4) 结果
    r = psql(remote_dsn,
             "select count(*) from feed_items where source_type='secondclass_post'",
             extra_env=env)
    print('\n远端二课数据条数: %s' % r.stdout.strip())
    r = psql(remote_dsn,
             "select min(feed_at)::date || ' ~ ' || max(feed_at)::date "
             "from feed_items where source_type='secondclass_post'", extra_env=env)
    print('时间跨度: %s' % r.stdout.strip())
    return 0


if __name__ == '__main__':
    sys.exit(main())
