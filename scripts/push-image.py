#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
push-image.py —— 无需 Docker 守护进程，把 build-image.py 生成的 docker-archive 镜像
直接推送到 DockerHub / 任意 Docker Registry V2（仅用 Python 标准库）。

用法:
  python scripts/push-image.py \
      --archive dist/dockerhub-0.0.101/resload-1.0.1-linux-amd64.tar \
      --repo <DOCKERHUB_USERNAME>/gams-resload \
      --tag 0.0.101 \
      --username <DOCKERHUB_USERNAME> \
      --password <DOCKERHUB_ACCESS_TOKEN>

也支持环境变量 DOCKERHUB_USERNAME / DOCKERHUB_TOKEN 代替命令行参数。
"""
import argparse
import base64
import hashlib
import json
import os
import sys
import tarfile
import urllib.error
import urllib.parse
import urllib.request

REGISTRY = "https://registry-1.docker.io"
AUTH_URL = "https://auth.docker.io/token"


def sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def http(method, url, data=None, headers=None):
    req = urllib.request.Request(url, data=data, method=method)
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=120) as resp:
            return resp.status, dict(resp.headers), resp.read()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read()


def bearer_token(repo: str, username: str, password: str, registry: str) -> str:
    scope = "repository:%s:pull,push" % repo
    if registry == REGISTRY:
        url = AUTH_URL + "?" + urllib.parse.urlencode({
            "service": "registry.docker.io", "scope": scope
        })
    else:
        url = registry.rstrip("/") + "/v2/token?" + urllib.parse.urlencode({"scope": scope})
    headers = {}
    if username:
        creds = base64.b64encode(("%s:%s" % (username, password)).encode()).decode()
        headers["Authorization"] = "Basic " + creds
    code, _, body = http("GET", url, headers=headers)
    if code != 200:
        raise RuntimeError("获取 Registry token 失败: HTTP %d %s" % (code, body.decode("utf-8", "replace")))
    return json.loads(body)["token"]


def upload_blob(registry: str, repo: str, token: str, data: bytes, digest: str):
    base = registry.rstrip("/") + "/v2/" + repo
    auth = {"Authorization": "Bearer " + token}
    code, headers, body = http("POST", base + "/blobs/uploads/", headers=auth)
    if code not in (202, 201):
        raise RuntimeError("发起 blob 上传失败: HTTP %d %s" % (code, body.decode("utf-8", "replace")))
    loc = headers.get("Location") or headers.get("location")
    if not loc:
        raise RuntimeError("Registry 未返回上传地址")
    if loc.startswith("/"):
        parsed = urllib.parse.urlparse(registry)
        loc = "%s://%s%s" % (parsed.scheme, parsed.netloc, loc)
    sep = "&" if "?" in loc else "?"
    loc = loc + sep + "digest=" + digest
    code, headers, body = http("PUT", loc, data=data, headers={
        **auth, "Content-Type": "application/octet-stream", "Content-Length": str(len(data))
    })
    if code == 307 or code == 308:
        redirect = headers.get("Location") or headers.get("location")
        code, _, body = http("PUT", redirect, data=data, headers={
            "Content-Type": "application/octet-stream", "Content-Length": str(len(data))
        })
    if code != 201:
        raise RuntimeError("上传 blob %s 失败: HTTP %d %s" % (digest, code, body.decode("utf-8", "replace")))
    print("  blob 已上传: %s (%d bytes)" % (digest[:19], len(data)))


def main():
    ap = argparse.ArgumentParser(description="Push docker-archive image to DockerHub / Registry V2")
    ap.add_argument("--archive", required=True, help="build-image.py 生成的 .tar 镜像包")
    ap.add_argument("--repo", required=True, help="目标仓库，如 myuser/gams-resload")
    ap.add_argument("--tag", required=True, help="目标标签，如 0.0.101")
    ap.add_argument("--username", default=os.getenv("DOCKERHUB_USERNAME", ""))
    ap.add_argument("--password", default=os.getenv("DOCKERHUB_TOKEN", ""))
    ap.add_argument("--registry", default=REGISTRY)
    args = ap.parse_args()

    if not args.username or not args.password:
        sys.exit("缺少 DockerHub 用户名或 Access Token（--username / --password 或环境变量）")
    if not os.path.isfile(args.archive):
        sys.exit("找不到镜像包: " + args.archive)

    with tarfile.open(args.archive, "r") as tf:
        manifest = json.loads(tf.extractfile("manifest.json").read().decode("utf-8"))[0]
        cfg_bytes = tf.extractfile(manifest["Config"]).read()
        layer_bytes = tf.extractfile(manifest["Layers"][0]).read()
    cfg = json.loads(cfg_bytes.decode("utf-8"))
    cfg_digest = "sha256:" + sha256(cfg_bytes)
    layer_digest = "sha256:" + sha256(layer_bytes)
    if cfg["rootfs"]["diff_ids"] != [layer_digest]:
        sys.exit("镜像包校验失败：layer digest 不匹配")

    token = bearer_token(args.repo, args.username, args.password, args.registry)
    print("认证成功，开始推送 %s:%s" % (args.repo, args.tag))
    upload_blob(args.registry, args.repo, token, cfg_bytes, cfg_digest)
    upload_blob(args.registry, args.repo, token, layer_bytes, layer_digest)

    out_manifest = {
        "schemaVersion": 2,
        "mediaType": "application/vnd.docker.distribution.manifest.v2+json",
        "config": {
            "mediaType": "application/vnd.docker.container.image.v1+json",
            "size": len(cfg_bytes),
            "digest": cfg_digest,
        },
        "layers": [{
            "mediaType": "application/vnd.docker.image.rootfs.diff.tar",
            "size": len(layer_bytes),
            "digest": layer_digest,
        }],
    }
    mb = json.dumps(out_manifest, separators=(",", ":")).encode("utf-8")
    url = args.registry.rstrip("/") + "/v2/%s/manifests/%s" % (args.repo, args.tag)
    code, _, body = http("PUT", url, data=mb, headers={
        "Authorization": "Bearer " + token,
        "Content-Type": "application/vnd.docker.distribution.manifest.v2+json",
        "Content-Length": str(len(mb)),
    })
    if code != 201:
        raise RuntimeError("推送 manifest 失败: HTTP %d %s" % (code, body.decode("utf-8", "replace")))
    print("推送完成: %s:%s  (manifest sha256:%s)" % (args.repo, args.tag, sha256(mb)))


if __name__ == "__main__":
    main()
