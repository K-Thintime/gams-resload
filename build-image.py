#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
build-image.py —— 不依赖 Docker 守护进程，把静态二进制封装成 docker load / ctr images import
都能直接识别的镜像 tar 包（docker-archive 格式）。仅使用 Python 标准库。

用法:
  python build-image.py --binary bin/resload-linux-amd64 --tag resload:1.0.0
  python build-image.py --binary bin/resload-linux-amd64 --tag resload:1.0.0 --gzip
"""
import argparse
import gzip
import hashlib
import io
import json
import os
import sys
import tarfile
import time

VERSION = "1.0.1"


def sha256_hex(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def build_layer(binary: bytes, epoch: int, path_in_image: str = "app/resload") -> bytes:
    """Create a tar layer containing the binary (root-owned, 0755) plus a writable /data dir for uid 65532."""
    buf = io.BytesIO()
    parts = path_in_image.split("/")
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.PAX_FORMAT) as tf:
        # parent directories of the binary
        for i in range(1, len(parts)):
            name = "/".join(parts[:i])
            ti = tarfile.TarInfo(name)
            ti.type = tarfile.DIRTYPE
            ti.mode = 0o755
            ti.mtime = epoch
            ti.uid = ti.gid = 0
            ti.uname = ti.gname = ""
            tf.addfile(ti)
        # writable data directory owned by the runtime user (default --data=state.json -> /data/state.json)
        ti = tarfile.TarInfo("data")
        ti.type = tarfile.DIRTYPE
        ti.mode = 0o755
        ti.mtime = epoch
        ti.uid = ti.gid = 65532
        ti.uname = ti.gname = ""
        tf.addfile(ti)
        ti = tarfile.TarInfo(path_in_image)
        ti.type = tarfile.REGTYPE
        ti.mode = 0o755
        ti.size = len(binary)
        ti.mtime = epoch
        ti.uid = ti.gid = 0
        ti.uname = ti.gname = ""
        tf.addfile(ti, io.BytesIO(binary))
    return buf.getvalue()


def split_tag(tag: str):
    """registry:5000/ns/name:1.0.0 -> ('registry:5000/ns/name', '1.0.0')"""
    slash = tag.rfind("/")
    colon = tag.rfind(":")
    if colon > slash:
        return tag[:colon], tag[colon + 1:]
    return tag, "latest"


def add_bytes(tf: tarfile.TarFile, name: str, data: bytes, epoch: int):
    ti = tarfile.TarInfo(name)
    ti.type = tarfile.REGTYPE
    ti.mode = 0o644
    ti.size = len(data)
    ti.mtime = epoch
    ti.uid = ti.gid = 0
    ti.uname = ti.gname = ""
    tf.addfile(ti, io.BytesIO(data))


def main():
    ap = argparse.ArgumentParser(description="将 resload 静态二进制打包为 Docker 镜像 tar（无需 Docker）")
    ap.add_argument("--binary", default="bin/resload-linux-amd64", help="Linux 静态二进制路径")
    ap.add_argument("--tag", default="resload:" + VERSION, help="镜像名:标签，例如 resload:1.0.0")
    ap.add_argument("--arch", default="amd64", choices=["amd64", "arm64"], help="目标 CPU 架构（海光 C86 为 amd64）")
    ap.add_argument("--out-dir", default="dist", help="输出目录")
    ap.add_argument("--gzip", action="store_true", help="同时生成 .tar.gz（便于 scp 传输）")
    args = ap.parse_args()

    if not os.path.isfile(args.binary):
        sys.exit("找不到二进制文件: %s（先执行构建，例如 make build-linux）" % args.binary)
    with open(args.binary, "rb") as f:
        binary = f.read()
    if len(binary) < 1 << 20:
        sys.exit("二进制文件异常（过小）: %s" % args.binary)

    epoch = int(time.time())
    created = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(epoch))
    repo, tag_name = split_tag(args.tag)
    os.makedirs(args.out_dir, exist_ok=True)

    layer = build_layer(binary, epoch, "app/resload")
    layer_digest = sha256_hex(layer)
    layer_id = layer_digest  # 64 hex chars, used as legacy layer directory name

    config = {
        "architecture": args.arch,
        "os": "linux",
        "created": created,
        "config": {
            "User": "65532:65532",
            "ExposedPorts": {"9797/tcp": {}},
            "Env": [
                "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
                "TZ=Asia/Shanghai",
            ],
            "Entrypoint": ["/app/resload"],
            "Cmd": ["server"],
            "WorkingDir": "/data",
            "Labels": {
                "org.opencontainers.image.title": "resload",
                "org.opencontainers.image.description": "Server CPU/Memory watermark scheduler (server + agent)",
                "org.opencontainers.image.version": VERSION,
            },
        },
        "rootfs": {"type": "layers", "diff_ids": ["sha256:" + layer_digest]},
        "history": [
            {"created": created, "created_by": "resload build-image.py (static binary, FROM scratch)"}
        ],
    }
    config_bytes = json.dumps(config, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
    config_name = sha256_hex(config_bytes) + ".json"

    manifest = [{
        "Config": config_name,
        "RepoTags": [args.tag],
        "Layers": [layer_id + "/layer.tar"],
    }]
    repositories = {repo: {tag_name: layer_id}}
    legacy_json = json.dumps({
        "id": layer_id,
        "created": created,
        "architecture": args.arch,
        "os": "linux",
        "config": config["config"],
    }, separators=(",", ":")).encode("utf-8")

    base = "resload-%s-linux-%s" % (VERSION, args.arch)
    out_tar = os.path.join(args.out_dir, base + ".tar")

    with tarfile.open(out_tar, "w", format=tarfile.PAX_FORMAT) as tf:
        add_bytes(tf, manifest_name(manifest), json.dumps(manifest, separators=(",", ":")).encode("utf-8"), epoch)
        add_bytes(tf, "repositories", json.dumps(repositories, separators=(",", ":")).encode("utf-8"), epoch)
        add_bytes(tf, config_name, config_bytes, epoch)
        add_bytes(tf, layer_id + "/VERSION", b"1.0", epoch)
        add_bytes(tf, layer_id + "/json", legacy_json, epoch)
        add_bytes(tf, layer_id + "/layer.tar", layer, epoch)

    if args.gzip:
        out_gz = out_tar + ".gz"
        with open(out_tar, "rb") as src, gzip.open(out_gz, "wb", compresslevel=9) as dst:
            dst.write(src.read())

    verify(out_tar, args.tag, args.arch)

    def mb(n):
        return "%.1f MB" % (n / 1048576.0)

    print("镜像包已生成（Docker archive 格式，docker load / ctr images import 均可导入）")
    print("  文件      : %s  (%s)" % (out_tar, mb(os.path.getsize(out_tar))))
    if args.gzip:
        print("  压缩包    : %s  (%s)" % (out_tar + ".gz", mb(os.path.getsize(out_tar + ".gz"))))
    print("  RepoTag   : %s" % args.tag)
    print("  平台      : linux/%s" % args.arch)
    print("  Config    : %s  (sha256:%s)" % (config_name, sha256_hex(config_bytes)))
    print("  Layer     : sha256:%s  (%s)" % (layer_digest, mb(len(layer))))
    print("  Entrypoint: /app/resload   Cmd: [server]   Expose: 9797/tcp   User: 65532:65532")


def manifest_name(manifest) -> str:
    return "manifest.json"


def verify(tar_path: str, tag: str, arch: str):
    """Re-open the archive and check internal consistency (config / layer / digest)."""
    with tarfile.open(tar_path, "r") as tf:
        names = tf.getnames()
        for need in ("manifest.json", "repositories"):
            if need not in names:
                sys.exit("镜像包自检失败：缺少 %s" % need)
        manifest = json.loads(tf.extractfile("manifest.json").read().decode("utf-8"))
        m = manifest[0]
        if m["RepoTags"] != [tag]:
            sys.exit("镜像包自检失败：RepoTags 不一致")
        cfg = json.loads(tf.extractfile(m["Config"]).read().decode("utf-8"))
        if cfg["architecture"] != arch or cfg["os"] != "linux":
            sys.exit("镜像包自检失败：平台信息不一致")
        layer_bytes = tf.extractfile(m["Layers"][0]).read()
        diff = sha256_hex(layer_bytes)
        if cfg["rootfs"]["diff_ids"] != ["sha256:" + diff]:
            sys.exit("镜像包自检失败：layer diff_id 不匹配")
        with tarfile.open(fileobj=io.BytesIO(layer_bytes), mode="r") as ltf:
            member = ltf.getmember("app/resload")
            exe = ltf.extractfile(member).read()
            if len(exe) != member.size or member.mode != 0o755:
                sys.exit("镜像包自检失败：层内二进制校验失败")


if __name__ == "__main__":
    main()
