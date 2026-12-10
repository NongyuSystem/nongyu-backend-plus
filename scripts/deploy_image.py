#!/usr/bin/env python3
"""上传镜像 tar 到服务器并执行 deploy.sh 部署。

deploy.sh 会：docker load → tag latest → 重建 server → 健康检查 → 失败自动回滚。
"""
import os
import sys
import time

import paramiko

PASS_FILE = r'H:\IT\program\web-program\nongyu-system\.gotmp\ssh_pass.txt'
GT = r'H:\IT\program\web-program\nongyu-system\.gotmp'
HOST = '103.236.88.53'
PORT = 44400
USER = 'root'


def main():
    sha = sys.argv[1] if len(sys.argv) > 1 else ''
    if not sha:
        print('用法: python scripts/deploy_image.py <sha>')
        return 2

    tar = os.path.join(GT, 'nongyu-%s.tar' % sha)
    if not os.path.exists(tar):
        print('找不到 tar: %s' % tar)
        return 2

    size_mb = os.path.getsize(tar) / 1024 / 1024
    print('tar: %s (%.1f MB)' % (tar, size_mb))

    pw = open(PASS_FILE, encoding='utf-8').read().strip()
    ssh = paramiko.SSHClient()
    ssh.set_missing_host_key_policy(paramiko.AutoAddPolicy())
    print('连接 %s@%s:%d' % (USER, HOST, PORT))
    ssh.connect(HOST, port=PORT, username=USER, password=pw,
                timeout=30, allow_agent=False, look_for_keys=False)
    print('连接成功')

    def run(cmd, timeout=300, label=None):
        if label:
            print('  $ %s' % label)
        i, o, e = ssh.exec_command(cmd, timeout=timeout)
        out = o.read().decode('utf-8', 'replace')
        err = e.read().decode('utf-8', 'replace')
        return o.channel.recv_exit_status(), out, err

    try:
        # 1) 上传
        print('\n[1/3] SFTP 上传 tar（%.1f MB）' % size_mb)
        sftp = ssh.open_sftp()
        remote = '/tmp/nongyu-%s.tar' % sha
        t0 = time.time()

        def cb(done, total):
            pct = 100.0 * done / total
            if int(pct) % 20 == 0:
                print('   %.0f%% (%d/%d 字节)' % (pct, done, total))

        sftp.put(tar, remote, callback=cb)
        sftp.close()
        print('   上传完成，耗时 %.1fs' % (time.time() - t0))

        code, out, err = run('ls -lh %s' % remote, label='ls -lh tar')
        print('   ' + out.strip())

        # 2) 部署
        print('\n[2/3] 执行 deploy.sh（含健康检查与自动回滚）')
        code, out, err = run(
            'cd /opt/nongyu && bash deploy.sh %s %s' % (remote, sha),
            timeout=600, label='bash deploy.sh %s %s' % (remote, sha))
        print('--- stdout ---')
        print(out.strip()[-2500:])
        if err.strip():
            print('--- stderr ---')
            print(err.strip()[-1200:])
        if code != 0:
            print('\n❌ 部署失败（脚本应已自动回滚）')
            return 1

        # 3) 校验
        print('\n[3/3] 校验新版本')
        code, out, err = run(
            'docker inspect nongyu-server --format "镜像={{.Config.Image}} 启动={{.State.StartedAt}}"')
        print('   ' + out.strip())
        code, out, err = run('curl -s -o /dev/null -w "%{http_code}" '
                             'http://127.0.0.1:8080/healthz')
        print('   healthz=' + out.strip())

        # 关键：确认新表存在（说明迁移 0020~0022 跑了）
        code, out, err = run(
            'docker exec nongyu-postgres psql -U nongyu -d nongyu -tAc '
            '"select to_regclass(\'public.feed_items\') is not null"')
        print('   feed_items 存在: ' + out.strip())

        code, out, err = run(
            'docker exec nongyu-postgres psql -U nongyu -d nongyu -tAc '
            '"select tablename from pg_tables where schemaname=\'public\' '
            'and tablename in (\'feed_items\',\'user_feed_affinity\','
            '\'feed_major_keywords\') order by 1"')
        print('   新建的 feed 相关表: ' + out.strip().replace('\n', ', '))

        print('\n✅ 部署完成')
        return 0
    finally:
        # 清理 tar（13.8MB 不占地方，但保持整洁）
        run('rm -f /tmp/nongyu-%s.tar' % sha)
        ssh.close()


if __name__ == '__main__':
    sys.exit(main())
