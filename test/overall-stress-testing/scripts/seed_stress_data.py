#!/usr/bin/env python3
"""生成并写入整体压测用的确定性基础数据。

数据全部使用独立 ID 段 / 名称前缀，不会修改已有业务数据：
- 用户：1001..1200（200 个，stress_user_*）
- 视频：5001..7000（2000 条，stress_video_*）
- 注释/消息/通知：20000+ ID 段
- 标签：stress_tag_0..stress_tag_9

重复执行会先删除本脚本的测试数据再重建。
用法：
    python3 test/overall-stress-testing/scripts/seed_stress_data.py
"""

from __future__ import annotations

import json
import subprocess
from datetime import datetime, timedelta
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
LOCAL_DIR = ROOT / "test" / "overall-stress-testing" / ".local"
SUMMARY_FILE = LOCAL_DIR / "seed-summary.json"

USER_ID_MIN = 1001
USER_COUNT = 200
USER_ID_MAX = USER_ID_MIN + USER_COUNT - 1

VIDEO_ID_MIN = 5001
VIDEO_COUNT = 2000
VIDEO_ID_MAX = VIDEO_ID_MIN + VIDEO_COUNT - 1

COMMENT_ID_MIN = 10001
TOP_COMMENT_COUNT = 2400
REPLY_COUNT = 600
COMMENT_ID_MAX = COMMENT_ID_MIN + TOP_COMMENT_COUNT + REPLY_COUNT - 1

NOTIFICATION_ID_MIN = 20001
NOTIFICATION_COUNT = 3000
NOTIFICATION_ID_MAX = NOTIFICATION_ID_MIN + NOTIFICATION_COUNT - 1

MESSAGE_ID_MIN = 30001
MESSAGE_SESSION_COUNT = 100
MESSAGE_PER_SESSION = 10
MESSAGE_ID_MAX = MESSAGE_ID_MIN + MESSAGE_SESSION_COUNT * MESSAGE_PER_SESSION - 1

TAG_COUNT = 10
TAG_NAMES = [f"stress_tag_{i}" for i in range(TAG_COUNT)]
LIKE_PER_USER = 50
FOLLOW_PER_USER = 10

# 与 k6_stress_user 相同的开发测试密码哈希（K6Pass12345）
BCRYPT_HASH = "$2a$10$jII51X5b4ttiOO5CSuuhkeebLZdz2HonWL9OdZhhim8Kii8Hylkyi"


def sql_value(value) -> str:
    if value is None:
        return "NULL"
    if isinstance(value, bool):
        return "1" if value else "0"
    if isinstance(value, (int, float)):
        return str(value)
    if isinstance(value, datetime):
        return "'" + value.strftime("%Y-%m-%d %H:%M:%S.%f")[:-3] + "'"
    escaped = str(value).replace("\\", "\\\\").replace("'", "\\'")
    return "'" + escaped + "'"


def chunked_insert(table: str, columns: list[str], rows: list[tuple], chunk_size: int = 500) -> list[str]:
    statements = []
    prefix = f"INSERT INTO {table} ({', '.join(columns)}) VALUES\n"
    for start in range(0, len(rows), chunk_size):
        chunk = rows[start : start + chunk_size]
        values = ",\n".join("(" + ", ".join(sql_value(v) for v in row) + ")" for row in chunk)
        statements.append(prefix + values + ";")
    return statements


def build_sql() -> tuple[str, dict]:
    now = datetime.now()
    users = []
    for i in range(USER_COUNT):
        uid = USER_ID_MIN + i
        users.append(
            (
                uid,
                f"stress_user_{uid}",
                BCRYPT_HASH,
                "/static/default_avatar.png",
                "overall stress seed user",
                now - timedelta(days=60) + timedelta(minutes=i),
                now,
            )
        )

    video_base = now - timedelta(days=45)
    videos = []
    for i in range(VIDEO_COUNT):
        vid = VIDEO_ID_MIN + i
        author_id = USER_ID_MIN + ((i * 7) % USER_COUNT)
        created_at = video_base + timedelta(minutes=30 * i)
        videos.append(
            (
                vid,
                author_id,
                f"stress_video_{vid}",
                f"overall stress test video {vid}",
                f"/upload/videos/stress_video_{vid}.mp4",
                "/static/default_avatar.png",
                created_at,
                0,
                i % 97,
                created_at,
                created_at,
            )
        )

    video_tags = []
    for i in range(VIDEO_COUNT):
        vid = VIDEO_ID_MIN + i
        tags = [TAG_NAMES[i % TAG_COUNT], TAG_NAMES[(i * 3 + 1) % TAG_COUNT]]
        for tag in tags:
            video_tags.append((vid, tag, now))

    socials = []
    for i in range(USER_COUNT):
        follower_id = USER_ID_MIN + i
        for k in range(FOLLOW_PER_USER):
            blogger_id = USER_ID_MIN + ((i + 1 + k * 3) % USER_COUNT)
            socials.append((follower_id, blogger_id, now - timedelta(days=10) + timedelta(minutes=i * 10 + k)))

    likes = []
    member_to_video = {}
    for i in range(USER_COUNT):
        uid = USER_ID_MIN + i
        for k in range(LIKE_PER_USER):
            video_idx = (i * 13 + k * 37) % VIDEO_COUNT
            vid = VIDEO_ID_MIN + video_idx
            likes.append((uid, vid, now - timedelta(days=9) + timedelta(minutes=i * 5 + k)))
            member_to_video.setdefault(uid, set()).add(vid)
            assert len(member_to_video[uid]) == k + 1, "like pair must be unique"

    top_comments = []
    for i in range(TOP_COMMENT_COUNT):
        cid = COMMENT_ID_MIN + i
        vid = VIDEO_ID_MIN + ((i * 17) % VIDEO_COUNT)
        uid = USER_ID_MIN + ((i * 11) % USER_COUNT)
        created_at = now - timedelta(days=20) + timedelta(minutes=i * 7)
        top_comments.append((cid, vid, uid, f"stress_user_{uid}", 0, f"stress_comment_{cid}", created_at))

    replies = []
    for i in range(REPLY_COUNT):
        cid = COMMENT_ID_MIN + TOP_COMMENT_COUNT + i
        parent = top_comments[(i * 13) % TOP_COMMENT_COUNT]
        parent_id = parent[0]
        vid = parent[1]
        uid = USER_ID_MIN + ((i * 19 + 3) % USER_COUNT)
        created_at = now - timedelta(days=5) + timedelta(minutes=i * 5)
        replies.append((cid, vid, uid, f"stress_user_{uid}", parent_id, f"stress_comment_{cid}", created_at))
    comments = top_comments + replies

    notifications = []
    seen_active_keys = set()
    for i in range(NOTIFICATION_COUNT):
        nid = NOTIFICATION_ID_MIN + i
        typ = ("like", "comment", "follow")[i % 3]
        g = i // 3
        actor_id = USER_ID_MIN + (g % USER_COUNT)
        receiver_idx = (g * 17 + 1 + (g // USER_COUNT)) % USER_COUNT
        receiver_id = USER_ID_MIN + receiver_idx
        if typ == "like":
            target_id = VIDEO_ID_MIN + (g % VIDEO_COUNT)
        elif typ == "comment":
            target_id = COMMENT_ID_MIN + (g % (TOP_COMMENT_COUNT + REPLY_COUNT))
        else:
            target_id = receiver_id

        # 极小概率与已有业务唯一键重复时，顺延 receiver 直到得到唯一的业务键。
        while receiver_id == actor_id or f"{actor_id}:{receiver_id}:{typ}:{target_id}" in seen_active_keys:
            receiver_idx = (receiver_idx + 1) % USER_COUNT
            receiver_id = USER_ID_MIN + receiver_idx
            if typ == "follow":
                target_id = receiver_id

        if typ == "like":
            content = f"stress notification: user {actor_id} liked video {target_id}"
        elif typ == "comment":
            content = f"stress notification: user {actor_id} commented {target_id}"
        else:
            content = f"stress notification: user {actor_id} followed user {receiver_id}"
        active_key = f"{actor_id}:{receiver_id}:{typ}:{target_id}"
        seen_active_keys.add(active_key)
        created_at = now - timedelta(days=7) + timedelta(minutes=i * 3)
        notifications.append(
            (
                nid,
                actor_id,
                receiver_id,
                typ,
                target_id,
                active_key,
                "active",
                content,
                i % 3 == 0,
                created_at,
                created_at,
            )
        )

    messages = []
    mid = MESSAGE_ID_MIN
    for s in range(MESSAGE_SESSION_COUNT):
        a = USER_ID_MIN + s
        b = USER_ID_MIN + ((s + 1) % USER_COUNT)
        session_id = f"{min(a, b)}_{max(a, b)}"
        for k in range(MESSAGE_PER_SESSION):
            sender_id, receiver_id = (a, b) if k % 2 == 0 else (b, a)
            created_at = now - timedelta(days=3) + timedelta(minutes=s * 10 + k)
            messages.append(
                (
                    mid,
                    session_id,
                    sender_id,
                    receiver_id,
                    f"stress_user_{sender_id}",
                    f"stress_message_{mid}",
                    k < 5,
                    created_at,
                )
            )
            mid += 1
    assert mid - 1 == MESSAGE_ID_MAX

    sql = [
        "SET NAMES utf8mb4;",
        # 只清理本脚本专属的测试数据，便于重复执行
        f"DELETE FROM notifications WHERE id BETWEEN {NOTIFICATION_ID_MIN} AND {NOTIFICATION_ID_MAX} OR actor_id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX} OR receiver_id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX};",
        f"DELETE FROM messages WHERE id BETWEEN {MESSAGE_ID_MIN} AND {MESSAGE_ID_MAX} OR sender_id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX} OR receiver_id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX};",
        f"DELETE FROM socials WHERE follower_id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX} OR blogger_id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX};",
        f"DELETE FROM likes WHERE user_id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX} OR video_id BETWEEN {VIDEO_ID_MIN} AND {VIDEO_ID_MAX};",
        f"DELETE FROM comments WHERE id BETWEEN {COMMENT_ID_MIN} AND {COMMENT_ID_MAX} OR video_id BETWEEN {VIDEO_ID_MIN} AND {VIDEO_ID_MAX} OR user_id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX};",
        f"DELETE FROM video_tag WHERE video_id BETWEEN {VIDEO_ID_MIN} AND {VIDEO_ID_MAX} OR tag IN ({', '.join(sql_value(t) for t in TAG_NAMES)});",
        f"DELETE FROM videos WHERE id BETWEEN {VIDEO_ID_MIN} AND {VIDEO_ID_MAX};",
        f"DELETE FROM users WHERE id BETWEEN {USER_ID_MIN} AND {USER_ID_MAX};",
    ]
    sql.extend(
        chunked_insert(
            "users",
            ["id", "user_name", "password", "avatar_url", "bio", "created_at", "updated_at"],
            users,
        )
    )
    sql.extend(
        chunked_insert(
            "videos",
            [
                "id",
                "author_id",
                "title",
                "description",
                "video_url",
                "cover_url",
                "create_time",
                "likes_count",
                "popularity",
                "created_at",
                "updated_at",
            ],
            videos,
        )
    )
    sql.extend(chunked_insert("video_tag", ["video_id", "tag", "created_at"], video_tags))
    sql.extend(chunked_insert("socials", ["follower_id", "blogger_id", "created_at"], socials))
    sql.extend(chunked_insert("likes", ["user_id", "video_id", "created_at"], likes))
    sql.extend(
        chunked_insert(
            "comments",
            ["id", "video_id", "user_id", "user_name", "parent_id", "content", "created_at"],
            comments,
        )
    )
    # 让视频的计数与预置点赞数据内部一致
    sql.append(
        f"""
UPDATE videos v
LEFT JOIN (
    SELECT video_id, COUNT(*) AS cnt
    FROM likes
    WHERE video_id BETWEEN {VIDEO_ID_MIN} AND {VIDEO_ID_MAX}
    GROUP BY video_id
) t ON t.video_id = v.id
SET v.likes_count = COALESCE(t.cnt, 0),
    v.popularity = COALESCE(t.cnt, 0) * 3 + (v.id % 97)
WHERE v.id BETWEEN {VIDEO_ID_MIN} AND {VIDEO_ID_MAX};
""".strip()
    )
    sql.extend(
        chunked_insert(
            "notifications",
            [
                "id",
                "actor_id",
                "receiver_id",
                "type",
                "target_id",
                "active_key",
                "status",
                "content",
                "is_read",
                "created_at",
                "updated_at",
            ],
            notifications,
        )
    )
    sql.extend(
        chunked_insert(
            "messages",
            ["id", "session_id", "sender_id", "receiver_id", "sender_name", "content", "is_read", "created_at"],
            messages,
        )
    )
    summary = {
        "generated_at": now.isoformat(timespec="seconds"),
        "users": {"id_min": USER_ID_MIN, "id_max": USER_ID_MAX, "count": USER_COUNT, "prefix": "stress_user_"},
        "videos": {"id_min": VIDEO_ID_MIN, "id_max": VIDEO_ID_MAX, "count": VIDEO_COUNT, "prefix": "stress_video_"},
        "comments": {"id_min": COMMENT_ID_MIN, "id_max": COMMENT_ID_MAX, "count": len(comments)},
        "notifications": {"id_min": NOTIFICATION_ID_MIN, "id_max": NOTIFICATION_ID_MAX, "count": len(notifications)},
        "messages": {"id_min": MESSAGE_ID_MIN, "id_max": MESSAGE_ID_MAX, "count": len(messages)},
        "video_tags": {"count": len(video_tags), "tags": TAG_NAMES},
        "likes": {"count": len(likes)},
        "socials": {"count": len(socials)},
        "sample_video_ids": [VIDEO_ID_MIN, VIDEO_ID_MIN + 1, VIDEO_ID_MIN + 2],
        "sample_user_ids": [USER_ID_MIN, USER_ID_MIN + 1, USER_ID_MIN + 2],
        "test_password": "K6Pass12345",
    }
    return "\n".join(sql) + "\n", summary


def main() -> None:
    LOCAL_DIR.mkdir(parents=True, exist_ok=True)
    sql, summary = build_sql()
    sql_file = LOCAL_DIR / "seed-stress.sql"
    sql_file.write_text(sql, encoding="utf-8")

    with sql_file.open("rb") as f:
        result = subprocess.run(
            ["docker", "compose", "exec", "-T", "mysql", "mysql", "-uroot", "-p123456", "feedsystem"],
            cwd=ROOT,
            stdin=f,
            capture_output=True,
        )
    if result.returncode != 0:
        raise SystemExit(f"seed failed:\n{result.stderr.decode(errors='replace')}")

    SUMMARY_FILE.write_text(json.dumps(summary, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print(f"seed ok: {SUMMARY_FILE}")
    print(json.dumps(summary, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
