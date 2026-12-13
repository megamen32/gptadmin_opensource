#!/usr/bin/env bash
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
out="${1:?usage: bash scripts/run_memory_benchmark.sh EXISTING_PRIVATE_OUTPUT_DIR [seconds]}"
seconds="${2:-60}"
test -d "$out"
out="$(cd "$out" && pwd)"
image="${BENCH_IMAGE:-node:22-bookworm}"
export GOMAXPROCS=2
for component in hub node shell; do
  if [ "$component" = shell ]; then module=go-shellmcp; cmd=shellmcp-go; else module=go-hub; cmd="gptadmin-$component"; fi
  (cd "$root/$module" && go build -p 2 -buildvcs=false -o "$out/$component" "./cmd/$cmd")
done
git -C "$root" rev-parse HEAD > "$out/source-commit.txt"
go version > "$out/go-version.txt"
docker image inspect "$image" --format '{{.Id}}' > "$out/image-id.txt"
sha256sum "$out/hub" "$out/node" "$out/shell" > "$out/binary-sha256.txt"
for component in hub shell node; do
  docker run --rm --network none --cpus=1 --memory=1g --memory-swap=1g --pids-limit=128 \
    --mount "type=bind,src=$out,dst=/bench,readonly" \
    --mount "type=bind,src=$root/scripts/memory_benchmark.py,dst=/benchmark.py,readonly" \
    --entrypoint python3 "$image" /benchmark.py "$component" "$seconds" | tee "$out/$component.json"
done
