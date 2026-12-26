mkdir -p ~/magisk-local/app && cd ~/magisk-local

cat << 'EOF' > docker-compose.yml
services:
  redis:
    image: redis:7.4-alpine
    command: ["redis-server", "--appendonly", "yes"]
    ports:
      - "127.0.0.1:6379:6379"
    volumes:
      - redis_data:/data
    healthcheck:
      test: ["CMD", "redis-cli", "ping"]
      interval: 5s
      timeout: 3s
      retries: 5

  lifecycle:
    build: .
    environment:
      REDIS_URL: "redis://redis:6379/0"
      PROVIDER: "docker"
      IDLE_TIMEOUT_SEC: "300"
      LOCK_TTL_MS: "15000"
    ports:
      - "127.0.0.1:8080:8080"
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
    depends_on:
      redis:
        condition: service_healthy
    restart: unless-stopped

volumes:
  redis_data:
EOF

cat << 'EOF' > requirements.txt
fastapi>=0.115,<1.0
uvicorn[standard]>=0.30,<1.0
redis>=5.2,<6.0
EOF

cat << 'EOF' > Dockerfile
FROM python:3.12-slim
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY app ./app
EXPOSE 8080
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8080"]
EOF

cat << 'EOF' > app/main.py
import os
import time
import uuid
from contextlib import asynccontextmanager
from typing import Optional

import redis.asyncio as redis
from fastapi import FastAPI, HTTPException, Request
from pydantic import BaseModel

REDIS_URL = os.getenv("REDIS_URL", "redis://127.0.0.1:6379/0")
PROVIDER = os.getenv("PROVIDER", "docker")
IDLE_TIMEOUT_SEC = int(os.getenv("IDLE_TIMEOUT_SEC", "300"))
LOCK_TTL_MS = int(os.getenv("LOCK_TTL_MS", "15000"))

IDLE_ZSET = "magisk:idle"
WARM_PREFIX = "magisk:warm:"
LOCK_PREFIX = "magisk:lock:"
SB_PREFIX = "magisk:sb:"

rdb: Optional[redis.Redis] = None


@asynccontextmanager
async def lifespan(_: FastAPI):
    global rdb
    rdb = redis.from_url(REDIS_URL, decode_responses=True)
    yield
    await rdb.aclose()


app = FastAPI(title="Magisk Lifecycle API (Local Skeleton)", lifespan=lifespan)


class CreateSandboxReq(BaseModel):
    profile: str = "default"
    snapshot_id: Optional[str] = None
    use_warm_pool: bool = True


async def acquire_lock(sb_id: str) -> Optional[str]:
    token = str(uuid.uuid4())
    ok = await rdb.set(f"{LOCK_PREFIX}{sb_id}", token, nx=True, px=LOCK_TTL_MS)
    return token if ok else None


async def release_lock(sb_id: str, token: str) -> None:
    script = """
    if redis.call("get", KEYS[1]) == ARGV[1] then
        return redis.call("del", KEYS[1])
    end
    return 0
    """
    await rdb.eval(script, 1, f"{LOCK_PREFIX}{sb_id}", token)


async def touch_activity(sb_id: str) -> int:
    now = int(time.time())
    await rdb.hset(f"{SB_PREFIX}{sb_id}", "last_active_at", now)
    await rdb.zadd(IDLE_ZSET, {sb_id: now + IDLE_TIMEOUT_SEC})
    return now


@app.get("/healthz")
async def healthz():
    await rdb.ping()
    return {"status": "ok", "provider": PROVIDER}


@app.post("/v1/sandboxes")
async def create_sandbox(req: CreateSandboxReq):
    sb_id = None
    if req.use_warm_pool:
        sb_id = await rdb.lpop(f"{WARM_PREFIX}{PROVIDER}:{req.profile}")

    now = int(time.time())
    if not sb_id:
        sb_id = f"sb-{uuid.uuid4().hex[:12]}"

    await rdb.hset(
        f"{SB_PREFIX}{sb_id}",
        mapping={
            "id": sb_id,
            "state": "READY",
            "provider": PROVIDER,
            "profile": req.profile,
            "snapshot_id": req.snapshot_id or "",
            "last_active_at": str(now),
            "endpoint": f"http://127.0.0.1:8080/proxy/{sb_id}",
        },
    )
    await rdb.zadd(IDLE_ZSET, {sb_id: now + IDLE_TIMEOUT_SEC})
    return await rdb.hgetall(f"{SB_PREFIX}{sb_id}")


@app.get("/v1/sandboxes/{sb_id}")
async def get_sandbox(sb_id: str):
    data = await rdb.hgetall(f"{SB_PREFIX}{sb_id}")
    if not data:
        raise HTTPException(status_code=404, detail="sandbox not found")
    return data


@app.post("/v1/sandboxes/{sb_id}/pause")
async def pause_sandbox(sb_id: str):
    token = await acquire_lock(sb_id)
    if not token:
        raise HTTPException(status_code=409, detail="transition in progress")
    try:
        data = await rdb.hgetall(f"{SB_PREFIX}{sb_id}")
        if not data:
            raise HTTPException(status_code=404, detail="sandbox not found")
        # Punto de costura: aquí invocas provider.snapshot(...) y provider.pause(...)
        await rdb.hset(f"{SB_PREFIX}{sb_id}", "state", "PAUSED")
        await rdb.zrem(IDLE_ZSET, sb_id)
        return await rdb.hgetall(f"{SB_PREFIX}{sb_id}")
    finally:
        await release_lock(sb_id, token)


@app.post("/v1/sandboxes/{sb_id}/resume")
async def resume_sandbox(sb_id: str):
    token = await acquire_lock(sb_id)
    if not token:
        raise HTTPException(status_code=409, detail="wake already in progress")
    try:
        data = await rdb.hgetall(f"{SB_PREFIX}{sb_id}")
        if not data:
            raise HTTPException(status_code=404, detail="sandbox not found")
        if data.get("state") != "READY":
            # Punto de costura: aquí invocas provider.resume(...) y esperas health check
            await rdb.hset(f"{SB_PREFIX}{sb_id}", "state", "READY")
        await touch_activity(sb_id)
        return await rdb.hgetall(f"{SB_PREFIX}{sb_id}")
    finally:
        await release_lock(sb_id, token)


@app.delete("/v1/sandboxes/{sb_id}")
async def delete_sandbox(sb_id: str):
    await rdb.zrem(IDLE_ZSET, sb_id)
    deleted = await rdb.delete(f"{SB_PREFIX}{sb_id}")
    if not deleted:
        raise HTTPException(status_code=404, detail="sandbox not found")
    return {"deleted": True, "id": sb_id}


@app.api_route("/proxy/{sb_id}", methods=["GET", "POST", "PUT", "DELETE"])
@app.api_route("/proxy/{sb_id}/{path:path}", methods=["GET", "POST", "PUT", "DELETE"])
async def wake_on_access(sb_id: str, request: Request, path: str = ""):
    data = await rdb.hgetall(f"{SB_PREFIX}{sb_id}")
    if not data:
        raise HTTPException(status_code=404, detail="sandbox not found")

    if data.get("state") == "PAUSED":
        token = await acquire_lock(sb_id)
        if token:
            try:
                # Single-flight wake: en producción, re-leer estado antes de reanudar
                await rdb.hset(f"{SB_PREFIX}{sb_id}", "state", "READY")
            finally:
                await release_lock(sb_id, token)

    await touch_activity(sb_id)
    return {
        "proxied": True,
        "sandbox_id": sb_id,
        "method": request.method,
        "path": path,
        "state": await rdb.hget(f"{SB_PREFIX}{sb_id}", "state"),
    }
EOF
