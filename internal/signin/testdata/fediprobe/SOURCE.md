# fediprobe の共通試験データの写し

fedisum は fediprobe を import しない(SUPPLY_CHAIN.md、2026-12-06 決定)。
ログイン欄の入力の解釈とサーバーの判定は internal/signin に実装し、
fediprobe の言語に依らない試験データをここに写してテストで回す。

- 元: gitlab.com/okin-jp-group/fediprobe
- コミット: d11c4823774a2d572ffd3b37bd184bdb237bd2ee (2026-12-07)
- 写したもの:
  - spec/inputs.json → inputs.json(ParseInput、全件)
  - spec/hosts.json → hosts.json(NormalizeHost、全件)
  - spec/vectors/*.json → vectors/(72 件。previous 付き=Resolver の記録の試験は対象外。
    判定は fedisum のログイン方式に読み替えて比べる。signin_test.go 参照)

fediprobe 側が更新されたら、同じ手順で写し直してこのファイルのコミットを更新する。
