#!/usr/bin/env python3
"""为整体压测用户池生成离线 HS256 JWT token。

token 使用根目录 .env.docker 中的 JWT_SECRET 签发，claims 与后端一致：
user_id / user_name / iss=feedsystem / iat / exp。
输出到 test/overall-stress-testing/.local/tokens.json（该目录不入库）。

用法：
    python3 test/overall-stress-testing/scripts/generate_tokens.py
    python3 test/overall-stress-testing/scripts/generate_tokens.py --ttl-hours 48
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import hmac
import json
import time
from datetime import datetime, timedelta
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]
LOCAL_DIR = ROOT / "test" / "overall-stress-testing" / ".local"
SUMMARY_FILE = LOCAL_DIR / "seed-summary.json"
TOKENS_FILE = LOCAL_DIR / "tokens.json"
ENV_DOCKER = ROOT / ".env.docker"


def load_env(path: Path) -> dict[str, str]:
    env: dict[str, str] = {}
    for raw in path.read_text(encoding="utf-8").splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        env[key.strip()] = value.strip().strip('"').strip("'")
    return env


def b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def sign_jwt(secret: str, user_id: int, user_name: str, issued_at: int, expires_at: int) -> str:
    header = {"alg": "HS256", "typ": "JWT"}
    payload = {
        "user_id": user_id,
        "user_name": user_name,
        "iss": "feedsystem",
        "iat": issued_at,
        "exp": expires_at,
    }
    signing_input = (
        b64url(json.dumps(header, separators=(",", ":"), ensure_ascii=False).encode("utf-8"))
        + "."
        + b64url(json.dumps(payload, separators=(",", ":"), ensure_ascii=False).encode("utf-8"))
    )
    signature = hmac.new(secret.encode("utf-8"), signing_input.encode("ascii"), hashlib.sha256).digest()
    return signing_input + "." + b64url(signature)


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--ttl-hours", type=int, default=24)
    args = parser.parse_args()

    if not SUMMARY_FILE.exists():
        raise SystemExit(f"缺少种子数据摘要 {SUMMARY_FILE}，请先执行 seed_stress_data.py")
    summary = json.loads(SUMMARY_FILE.read_text(encoding="utf-8"))
    env = load_env(ENV_DOCKER)
    secret = env.get("JWT_SECRET", "")
    if len(secret) < 32:
        raise SystemExit("JWT_SECRET 缺失或不足 32 字节，请检查 .env.docker")

    now = int(time.time())
    expires_at = now + args.ttl_hours * 3600
    users = []
    user_range = summary["users"]
    for uid in range(user_range["id_min"], user_range["id_max"] + 1):
        user_name = f"stress_user_{uid}"
        users.append(
            {
                "id": uid,
                "user_name": user_name,
                "token": sign_jwt(secret, uid, user_name, now, expires_at),
            }
        )

    payload = {
        "base_url": "http://localhost/api",
        "sse_url": "http://localhost/sse",
        "generated_at": datetime.now().isoformat(timespec="seconds"),
        "expires_at": datetime.fromtimestamp(expires_at).isoformat(timespec="seconds"),
        "ttl_hours": args.ttl_hours,
        "users": users,
        "video_ids": [summary["videos"]["id_min"], summary["videos"]["id_max"]],
        "tag_names": summary["video_tags"]["tags"],
        "sample_video_ids": summary["sample_video_ids"],
        "sample_user_ids": summary["sample_user_ids"],
    }
    LOCAL_DIR.mkdir(parents=True, exist_ok=True)
    TOKENS_FILE.write_text(json.dumps(payload, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print(f"tokens ok: {TOKENS_FILE} ({len(users)} users, ttl={args.ttl_hours}h)")


if __name__ == "__main__":
    main()
