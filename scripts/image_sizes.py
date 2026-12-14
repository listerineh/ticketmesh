"""Reads `docker save` from stdin and prints "<shipped bytes> <unpacked bytes> <layers>".

Shipped is what a registry stores and a pull downloads: each layer compressed (gzip). Unpacked
is what the layers take once extracted. It works for both of Docker's image stores: the
containerd store saves layers already compressed, the classic one saves them as plain tars, so
each layer is measured both ways whatever form it arrives in. Used by image-report.sh.
"""

import json
import sys
import tarfile
import zlib

CHUNK = 1 << 20


def measure(stream):
    """Returns (shipped, unpacked) for one layer blob."""
    head = stream.read(4)
    if head[:2] == b"\x1f\x8b":  # gzip: shipped as is, unpacked by inflating it
        shipped, unpacked = len(head), 0
        inflate = zlib.decompressobj(zlib.MAX_WBITS | 16)
        unpacked += len(inflate.decompress(head))
        while chunk := stream.read(CHUNK):
            shipped += len(chunk)
            unpacked += len(inflate.decompress(chunk))
        return shipped, unpacked + len(inflate.flush())
    if (
        head == b"\x28\xb5\x2f\xfd"
    ):  # zstd: no decoder in the standard library before 3.14
        shipped = len(head) + sum(len(c) for c in iter(lambda: stream.read(CHUNK), b""))
        return shipped, None
    # A plain tar: unpacked as is, shipped as gzip would compress it.
    unpacked = len(head)
    deflate = zlib.compressobj(6, zlib.DEFLATED, zlib.MAX_WBITS | 16)
    shipped = len(deflate.compress(head))
    while chunk := stream.read(CHUNK):
        unpacked += len(chunk)
        shipped += len(deflate.compress(chunk))
    return shipped + len(deflate.flush()), unpacked


def main():
    sizes, manifest = {}, None
    with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as archive:
        for member in archive:
            if not member.isfile():
                continue
            data = archive.extractfile(member)
            if member.name == "manifest.json":
                manifest = json.load(data)
            elif member.size > 0:
                sizes[member.name] = measure(data)
    if not manifest:
        sys.exit("no manifest.json in the saved image")
    layers = manifest[0]["Layers"]
    shipped = sum(sizes[name][0] for name in layers)
    unpacked = [sizes[name][1] for name in layers]
    total = "?" if None in unpacked else sum(unpacked)
    print(shipped, total, len(layers))


if __name__ == "__main__":
    main()
