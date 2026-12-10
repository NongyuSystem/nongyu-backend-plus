#!/usr/bin/env python3
"""二课历史活动爬虫：从 i川农拉全量活动并回灌到本仓 feed。

## 为什么需要它

本仓的二课数据靠客户端回灌（用户打开 App 才会提交），
结果是：**新部署的服务器什么数据都没有**，用户第一次进内容流看到空列表。
本脚本预先爬取历史活动填补这个空白。

## 用法

    # 冒烟测试（只爬 2 页 + 5 条详情，验证链路）
    python scripts/crawl_secondclass.py --smoke

    # 全量爬取（约 38 分钟）
    python scripts/crawl_secondclass.py

    # 只爬到指定页（断点续爬）
    python scripts/crawl_secondclass.py --max-page 100

## 依赖

- `DUOSHOU_TOKEN` 环境变量，或 `--token`：i川农 x-access-token
- `DATABASE_URL` 环境变量：PostgreSQL DSN

token 获取方式见 docs/tech/实测-二课活动新接口与字段提取.md：
登录 `POST /user/login/v1.0.0/snoLogin`（表单）后取 `content.token`。

## 设计要点

1. **幂等**：按 (source_type, source_id) upsert，重复跑不会产生重复数据，
   只会刷新字段（适合每天跑一次追新活动）。
2. **断点续爬**：`--start-page` 从指定页开始，配合日志可恢复。
3. **限速**：每条详情间隔 120ms，避免给学校服务器压力。
4. **失败不中断**：单条详情失败跳过并记录，继续下一条。
"""

import argparse
import json
import os
import random
import re
import string
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = 'https://jk.sicau.edu.cn'
PU_VERSION = '12.10.0.10010599'

# 与 internal/content/feed/contact.go 保持一致的提取规则。
# 这里重复实现是因为爬虫是独立脚本（不进 Go 编译单元），
# 但规则必须同步——改动时两处一起改。
#
# ⚠️ 中文区间写法在两种语言里**正好相反**：
#     Go     : `\x{4e00}-\x{9fa5}`   （Go 不支持 \u4e00，会 panic）
#     Python : `\u4e00-\u9fa5`       （Python 不支持 \x{..}，会 re.error）
# 从 Go 侧抄正则过来时必须改写法，否则脚本直接起不来。
PHONE_RE = re.compile(r'1[3-9]\d{9}')
EMAIL_RE = re.compile(r'[\w.\-]+@[\w.\-]+')
GROUP_RE = re.compile(r'[^\n]{0,26}群[^\n\d]{0,14}(\d{6,12})')
QQ_RE = re.compile(r'(?:QQ|Qq|qq|扣扣)[^\n\d群]{0,14}(\d{6,12})')
NAME_PHONE_RE = re.compile(r'([\u4e00-\u9fa5]{2,4})\s*[（(]?\s*(1[3-9]\d{9})')
NAME_QQ_RE = re.compile(r'([\u4e00-\u9fa5]{2,4})\s*[（(]?\s*(?:qq|QQ|Qq|扣扣)[：:\s]*(\d{6,12})')
LABEL_NAME_RE = re.compile(r'(?:负责人|联系人)[^：:\n]{0,6}[：:]\s*([\u4e00-\u9fa5]{2,4})')
NAME_COLON_RE = re.compile(r'([\u4e00-\u9fa5]{2,4})\s*[：:]\s*(\d{6,12})')
SCORE_RE = re.compile(r'(?:基础分|附加分|赋分|加分|二课分)[^\n]{0,80}')

NOT_PERSON = {
    '联系方式', '负责人', '联系人', '及联系方', '综合办', '办公室',
    '学生会', '活动群', '咨询群', '答疑群', '报名群', '工作群',
    '同学', '老师', '部长', '主席',
}


def log(msg):
    print(msg, flush=True)


def post_form(path, data, token, timeout=25, retries=3):
    """POST 表单（i川农全部接口都用表单编码，不是 JSON）。"""
    body = urllib.parse.urlencode(data).encode('utf-8')
    headers = {
        'x-access-token': token,
        'pu-version': PU_VERSION,
        'client-os-type': 'android',
        'Content-Type': 'application/x-www-form-urlencoded',
    }
    last_err = None
    for attempt in range(retries):
        try:
            req = urllib.request.Request(BASE + path, data=body, headers=headers, method='POST')
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return json.loads(resp.read().decode('utf-8'))
        except Exception as e:
            last_err = e
            if attempt < retries - 1:
                time.sleep(1.5 * (attempt + 1))
    raise last_err


def extract_contact(desc):
    """从 description 提取参与方式与联系人（与 Go 侧规则一致）。"""
    out = {'groupNos': [], 'qqs': [], 'phones': [], 'contactNames': [], 'scoreText': ''}
    if not desc:
        return out

    # 先抹掉 email，避免 xxx@qq.com 里的数字被误判
    masked = desc
    for e in EMAIL_RE.findall(desc):
        masked = masked.replace(e, ' ' * len(e))

    out['phones'] = list(dict.fromkeys(PHONE_RE.findall(masked)))

    group_set = set()
    for m in GROUP_RE.finditer(masked):
        num = m.group(1)
        if PHONE_RE.fullmatch(num):
            continue
        if num not in group_set:
            group_set.add(num)
            out['groupNos'].append(num)

    for m in QQ_RE.finditer(masked):
        num = m.group(1)
        if num in group_set or PHONE_RE.fullmatch(num):
            continue
        if num not in out['qqs']:
            out['qqs'].append(num)

    names = []

    def add_name(n):
        if n in NOT_PERSON or not (2 <= len(n) <= 4):
            return
        if n not in names:
            names.append(n)

    for m in NAME_PHONE_RE.finditer(masked):
        add_name(m.group(1))
    for m in NAME_QQ_RE.finditer(masked):
        add_name(m.group(1))
    for m in LABEL_NAME_RE.finditer(masked):
        add_name(m.group(1))
    for m in NAME_COLON_RE.finditer(masked):
        add_name(m.group(1))
    out['contactNames'] = names

    sm = SCORE_RE.search(masked)
    if sm:
        out['scoreText'] = sm.group(0).strip()[:200]

    return out


def summary_without_contact(desc, contact):
    """生成不含联系方式的摘要（列表页所有人可见）。"""
    if not desc:
        return ''
    masked = desc
    for v in contact['phones'] + contact['qqs'] + contact['groupNos']:
        masked = masked.replace(v, ' ')
    masked = ' '.join(masked.split())
    return masked[:120]


def to_activity(detail):
    """把详情对象映射成回灌格式（字段名与 Go 侧 ActivityInput 对齐）。"""
    tags = []
    for t in (detail.get('tagNames') or []):
        if isinstance(t, dict) and t.get('name'):
            tags.append(t['name'])
        elif isinstance(t, str) and t:
            tags.append(t)

    def names_of(key):
        out = []
        for c in (detail.get(key) or []):
            if isinstance(c, dict):
                v = c.get('name') or c.get('collegeName') or c.get('className')
            else:
                v = str(c)
            if v:
                out.append(v)
        return out

    rp = detail.get('realPeriod')
    return {
        'id': str(detail.get('id') or ''),
        'title': detail.get('title') or '',
        'description': detail.get('description') or '',
        'logo': detail.get('logo') or '',
        'addr': detail.get('addr') or '',
        'signupStartTime': detail.get('signupStartTime') or '',
        'signupEndTime': detail.get('signupEndTime') or '',
        'startTime': detail.get('startTime') or '',
        'endTime': detail.get('endTime') or '',
        'realPeriod': '' if rp is None else str(rp),
        'statusName': detail.get('statusName') or '',
        'typeName': detail.get('typeName') or '',
        'tagNames': tags,
        'allowCollegeNames': names_of('allowCollegeNames'),
        'allowClassNames': names_of('allowClassNames'),
        'groupName': detail.get('groupName') or '',
        'gid': str(detail.get('gid') or ''),
    }


def submit_activities(activities, dsn_note=''):
    """把活动写到本地 feed_items。

    这里直接调本仓的 Go 二进制（cmd/crawl-submit）而不是用 psycopg2，
    避免给 Python 加数据库驱动依赖。Go 侧复用 feed.Service.SubmitActivities，
    保证与客户端回灌走同一条入库逻辑（含提取、分层、幂等）。
    """
    import subprocess
    import tempfile

    with tempfile.NamedTemporaryFile('w', suffix='.json', delete=False, encoding='utf-8') as f:
        json.dump({'activities': activities}, f, ensure_ascii=False)
        path = f.name

    try:
        exe = os.path.join('bin', 'crawl-submit.exe')
        if not os.path.exists(exe):
            exe = os.path.join('bin', 'crawl-submit')
        if not os.path.exists(exe):
            raise RuntimeError(
                '找不到 bin/crawl-submit。请先构建：\n'
                '  go build -o bin/crawl-submit ./cmd/crawl-submit')

        proc = subprocess.run([exe, '-payload', path],
                              capture_output=True, text=True, encoding='utf-8')
        if proc.returncode != 0:
            raise RuntimeError('回灌失败: %s\n%s' % (proc.stderr, proc.stdout))
        return proc.stdout.strip()
    finally:
        try:
            os.unlink(path)
        except OSError:
            pass


def main():
    ap = argparse.ArgumentParser(description='二课历史活动爬虫')
    ap.add_argument('--token', default=os.environ.get('DUOSHOU_TOKEN', ''),
                    help='i川农 x-access-token（默认读 DUOSHOU_TOKEN 环境变量）')
    ap.add_argument('--smoke', action='store_true',
                    help='冒烟测试：只爬 2 页 + 5 条详情')
    ap.add_argument('--start-page', type=int, default=1, help='起始页（断点续爬）')
    ap.add_argument('--max-page', type=int, default=0,
                    help='最多爬到第几页（0=不限制，直到空页）')
    ap.add_argument('--interval', type=float, default=0.12,
                    help='每条详情的间隔秒数（默认 0.12）')
    ap.add_argument('--batch', type=int, default=30,
                    help='每累积多少条回灌一次（默认 30）')
    args = ap.parse_args()

    token = args.token
    if not token:
        log('错误：缺少 token。用 --token 或设置 DUOSHOU_TOKEN 环境变量。')
        return 2

    page_limit = args.max_page or (2 if args.smoke else 0)
    detail_limit = 5 if args.smoke else 0

    log('=== 二课爬虫启动 ===')
    log('模式: %s' % ('冒烟测试' if args.smoke else '全量'))
    log('起始页: %d  页数上限: %s  详情上限: %s' %
        (args.start_page, page_limit or '不限', detail_limit or '不限'))

    # 1) 逐页拉列表
    all_items = []
    page = args.start_page
    empty_streak = 0
    while True:
        if page_limit and page > page_limit:
            log('已达页数上限 %d' % page_limit)
            break
        try:
            j = post_form('/act/actInfo/v1.0.0/getUserSchoolActList',
                          {'page': page, 'sortType': 2}, token)
        except Exception as e:
            log('第 %d 页列表失败: %s' % (page, e))
            break

        content = j.get('content') or []
        if not content:
            empty_streak += 1
            if empty_streak >= 2:
                log('连续 %d 页为空，判定到底' % empty_streak)
                break
        else:
            empty_streak = 0
            all_items.extend(content)
            if page % 20 == 0 or page <= 3:
                times = sorted(x.get('startTime') or '' for x in content)
                log('  第 %d 页: %d 条  %s ~ %s' %
                    (page, len(content), times[0][:10], times[-1][:10]))
        page += 1
        time.sleep(args.interval)

    log('列表合计: %d 条' % len(all_items))
    if not all_items:
        log('没有拿到任何活动，终止')
        return 1

    # 去重（同一活动可能跨页出现）
    uniq = {}
    for it in all_items:
        uniq[it['id']] = it
    log('去重后: %d 条' % len(uniq))

    # 2) 逐条拉详情
    ids = list(uniq.keys())
    if detail_limit:
        ids = ids[:detail_limit]

    pending = []
    ok = fail = 0
    t_start = time.time()
    for i, aid in enumerate(ids, 1):
        try:
            j = post_form('/act/actInfo/v1.0.0/getActDetail', {'actId': aid}, token)
            detail = j.get('content') or j.get('data') or {}
            if not detail:
                fail += 1
                continue
            pending.append(to_activity(detail))
            ok += 1
        except Exception as e:
            fail += 1
            if fail <= 5:
                log('  详情 %s 失败: %s' % (aid, e))

        if i % 50 == 0:
            elapsed = time.time() - t_start
            rate = i / elapsed if elapsed else 0
            log('  详情进度 %d/%d  ok=%d fail=%d  %.1f 条/秒' %
                (i, len(ids), ok, fail, rate))

        # 累积到 batch 就回灌，避免内存堆积与中途失败全丢
        if len(pending) >= args.batch:
            out = submit_activities(pending)
            log('  [回灌] %s' % out.replace('\n', ' | '))
            pending = []

        time.sleep(args.interval)

    if pending:
        out = submit_activities(pending)
        log('  [回灌] %s' % out.replace('\n', ' | '))

    elapsed = time.time() - t_start
    log('')
    log('=== 完成 ===')
    log('列表 %d 条 → 详情成功 %d / 失败 %d，耗时 %.1f 分钟' %
        (len(uniq), ok, fail, elapsed / 60))
    return 0 if ok > 0 else 1


if __name__ == '__main__':
    sys.exit(main())
