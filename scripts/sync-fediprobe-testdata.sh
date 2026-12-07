#!/bin/sh
# fediprobe の共通試験データを internal/signin/testdata/fediprobe/ へ写す。
# fedisum は fediprobe を import しない(SUPPLY_CHAIN.md)ため、写しが古びると
# 判定のずれが静かに溜まる。このスクリプトと CI ジョブ fediprobe-sync-check で担保する。
#
# 使い方:
#   scripts/sync-fediprobe-testdata.sh <fediprobe のチェックアウト>
#   scripts/sync-fediprobe-testdata.sh --check <fediprobe のチェックアウト>
#
# --check は写さず、差分があれば一覧を出して非ゼロで終わる(CI 用)。
set -eu

check=0
if [ "${1:-}" = "--check" ]; then
	check=1
	shift
fi
src=${1:-}
if [ -z "$src" ] || [ ! -f "$src/spec/inputs.json" ] || [ ! -f "$src/spec/hosts.json" ] || [ ! -d "$src/spec/vectors" ]; then
	echo "usage: $0 [--check] <fediprobe checkout>" >&2
	exit 2
fi

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
dst="$root/internal/signin/testdata/fediprobe"
commit=$(git -C "$src" rev-parse HEAD)
date=$(git -C "$src" log -1 --format=%cs "$commit")
count=$(ls "$src/spec/vectors"/*.json | wc -l | tr -d ' ')

# SOURCE.md はこのスクリプトが生成する。手で編集しない。
source_md() {
	cat <<EOF
# fediprobe の共通試験データの写し

fedisum は fediprobe を import しない(SUPPLY_CHAIN.md、2026-12-06 決定)。
ログイン欄の入力の解釈とサーバーの判定は internal/signin に実装し、
fediprobe の言語に依らない試験データをここに写してテストで回す。

- 元: gitlab.com/okin-jp-group/fediprobe
- コミット: $commit ($date)
- 写したもの:
  - spec/inputs.json → inputs.json(ParseInput、全件)
  - spec/hosts.json → hosts.json(NormalizeHost、全件)
  - spec/vectors/*.json → vectors/($count 件。previous 付き=Resolver の記録の試験は対象外。
    判定は fedisum のログイン方式に読み替えて比べる。signin_test.go 参照)

fediprobe 側が更新されたら、scripts/sync-fediprobe-testdata.sh で写し直す。
CI ジョブ fediprobe-sync-check が fediprobe の main との差分を検出する。
EOF
}

diffs=""
note() { diffs="$diffs
  $1"; }

for f in inputs.json hosts.json; do
	cmp -s "$src/spec/$f" "$dst/$f" || note "$f"
done
for f in "$src"/spec/vectors/*.json; do
	b=$(basename "$f")
	cmp -s "$f" "$dst/vectors/$b" || note "vectors/$b"
done
for f in "$dst"/vectors/*.json; do
	b=$(basename "$f")
	[ -f "$src/spec/vectors/$b" ] || note "vectors/$b (fediprobe 側に無い)"
done
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
source_md >"$tmp"
cmp -s "$tmp" "$dst/SOURCE.md" || note "SOURCE.md (コミット $commit)"

if [ "$check" = 1 ]; then
	if [ -n "$diffs" ]; then
		echo "fediprobe の試験データ写しが古いです(fediprobe $commit):$diffs"
		echo "同期: scripts/sync-fediprobe-testdata.sh <fediprobe のチェックアウト>"
		exit 1
	fi
	echo "fediprobe の試験データ写しは最新です($commit、ベクタ $count 件)"
	exit 0
fi

mkdir -p "$dst/vectors"
cp "$src/spec/inputs.json" "$dst/inputs.json"
cp "$src/spec/hosts.json" "$dst/hosts.json"
cp "$src"/spec/vectors/*.json "$dst/vectors/"
for f in "$dst"/vectors/*.json; do
	b=$(basename "$f")
	[ -f "$src/spec/vectors/$b" ] || rm "$f"
done
source_md >"$dst/SOURCE.md"
if [ -n "$diffs" ]; then
	echo "同期しました(fediprobe $commit、ベクタ $count 件)。差分:$diffs"
else
	echo "既に最新です(fediprobe $commit、ベクタ $count 件)"
fi
