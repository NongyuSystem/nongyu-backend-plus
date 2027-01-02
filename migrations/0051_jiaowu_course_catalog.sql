-- 0051_jiaowu_course_catalog.sql：全校共享开课目录（选课静态信息）。
--
-- 设计原则：
--   1. 只存静态/快照字段（课程编号、名称、教师、时间、周次、教室、校区、优选专业、
--      以及同步时刻的计划/已选/余容人数快照），供全校学生共享浏览、搜索、筛选与课表冲突检测。
--   2. 严禁存储会每次请求变化的动态操作 token（kai / temp / bianhao / actionUrl）：
--      学生真正点击「选课/抢课」时仍必须用自己的教务会话实时拉取最新页面拿到有效 token。

BEGIN;

CREATE TABLE IF NOT EXISTS jiaowu_course_catalog (
    id                  BIGSERIAL   PRIMARY KEY,
    semester            TEXT        NOT NULL,
    category            TEXT        NOT NULL DEFAULT '',
    course_code         TEXT        NOT NULL,
    course_number       TEXT        NOT NULL DEFAULT '',
    department          TEXT        NOT NULL DEFAULT '',
    course_id_with_name TEXT        NOT NULL DEFAULT '',
    course_name         TEXT        NOT NULL,
    course_type         TEXT        NOT NULL DEFAULT '',
    classroom           TEXT        NOT NULL DEFAULT '',
    schedule_time       TEXT        NOT NULL DEFAULT '',
    week_range          TEXT        NOT NULL DEFAULT '',
    credits             TEXT        NOT NULL DEFAULT '',
    lecture_hours       TEXT        NOT NULL DEFAULT '',
    lab_hours           TEXT        NOT NULL DEFAULT '',
    practice_hours      TEXT        NOT NULL DEFAULT '',
    total_hours         TEXT        NOT NULL DEFAULT '',
    teacher             TEXT        NOT NULL DEFAULT '',
    planned_count       INTEGER     NOT NULL DEFAULT 0,
    selected_count      INTEGER     NOT NULL DEFAULT 0,
    remaining_count     INTEGER     NOT NULL DEFAULT 0,
    preferred_major     TEXT        NOT NULL DEFAULT '',
    is_locked           BOOLEAN     NOT NULL DEFAULT false,
    campus              TEXT        NOT NULL DEFAULT '',
    course_category     TEXT        NOT NULL DEFAULT '',
    course_system       TEXT        NOT NULL DEFAULT '',
    schedule_type       TEXT        NOT NULL DEFAULT '',
    is_single_lab       BOOLEAN     NOT NULL DEFAULT false,
    synced_at           TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT jiaowu_course_catalog_unique UNIQUE (semester, course_code)
);

CREATE INDEX IF NOT EXISTS jiaowu_course_catalog_campus_idx
    ON jiaowu_course_catalog (semester, campus);

CREATE INDEX IF NOT EXISTS jiaowu_course_catalog_category_idx
    ON jiaowu_course_catalog (semester, category);

CREATE INDEX IF NOT EXISTS jiaowu_course_catalog_type_idx
    ON jiaowu_course_catalog (semester, course_type);

COMMIT;
