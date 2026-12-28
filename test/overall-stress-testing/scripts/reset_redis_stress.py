#!/usr/bin/env python3
"""清理整体压测相关的 Redis 状态。

只清理：
- 所有 ratelimit:*（重置限流窗口，避免上一轮残留 429）
- 压测用户 1001..1200 / 压测视频 5001..7000 对应的缓存 key
- 点赞榜、通知锁、MQ 幂等事件 key
不清 refresh_token / blacklist_token，不影响已有登录会话。
"""

from __future__ import annotations

import subprocess
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
ENV_DOCKER = ROOT / ".env.docker"

USER_MIN, USER_MAX = 1001, 1200
VIDEO_MIN, VIDEO_MAX = 5001, 7000


def load_env(path: Path) -> dict[str, str]:
    env: dict[str, str] = {}
    for raw in path.read_text(encoding="utf-8").splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        env[key.strip()] = value.strip().strip('"').strip("'")
    return env


def in_range(value: str, lo: int, hi: int) -> bool:
    try:
        return lo <= int(value) <= hi
    except ValueError:
        return False


def should_delete(key: str) -> bool:
    if key.startswith("ratelimit:"):
        return True
    if key == "video:videos":
        return True
    if key.startswith("notif:lock:"):
        return True
    if key.startswith("mq:like_event_id:") or key.startswith("mq_comment_event_id:"):
        return True

    if key.startswith("video:detail:"):
        return in_range(key.split(":")[2], VIDEO_MIN, VIDEO_MAX)
    if key.startswith("comment:video:cnt:"):
        return in_range(key.split(":")[3], VIDEO_MIN, VIDEO_MAX)
    if key.startswith("like:user:placeholder:"):
        rest = key[len("like:user:placeholder:") :].split(":")
        return bool(rest) and in_range(rest[0], USER_MIN, USER_MAX)
    if key.startswith("like:user:"):
        return in_range(key.split(":")[2], USER_MIN, USER_MAX)
    if key.startswith("like:video:"):
        return in_range(key.split(":")[2], VIDEO_MIN, VIDEO_MAX)
    if key.startswith("unread:"):
        return in_range(key.split(":")[1], USER_MIN, USER_MAX)
    if key.startswith("im:sessions:"):
        return in_range(key.split(":")[2], USER_MIN, USER_MAX)
    if key.startswith("im:session_detail:"):
        rest = key[len("im:session_detail:") :].split(":")
        return any(in_range(p, USER_MIN, USER_MAX) for p in rest[:2])
    if key.startswith("social:bloggers:uid:") or key.startswith("social:followers:uid:"):
        return in_range(key.split(":")[3], USER_MIN, USER_MAX)
    return False


def main() -> None:
    password = load_env(ENV_DOCKER).get("REDIS_PASSWORD", "123456")
    base = [
        "docker",
        "compose",
        "exec",
        "-T",
        "redis",
        "redis-cli",
        "--no-auth-warning",
        "-a",
        password,
    ]

    scan = subprocess.run(base + ["--scan"], cwd=ROOT, capture_output=True, text=True)
    if scan.returncode != 0:
        raise SystemExit(f"redis scan failed: {scan.stderr}")

    keys = [line.strip() for line in scan.stdout.splitlines() if line.strip()]
    targets = [key for key in keys if should_delete(key)]
    deleted = 0
    for start in range(0, len(targets), 200):
        chunk = targets[start : start + 200]
        result = subprocess.run(base + ["DEL", *chunk], cwd=ROOT, capture_output=True, text=True)
        if result.returncode != 0:
            raise SystemExit(f"redis del failed: {result.stderr}")
        deleted += int(result.stdout.strip() or 0)

    print(f"redis reset ok: scanned={len(keys)} matched={len(targets)} deleted={deleted}")


if __name__ == "__main__":
    main()
