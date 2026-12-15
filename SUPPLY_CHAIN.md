# 依存とサプライチェーンの方針

- 直接依存は `modernc.org/sqlite`(CGO なしで SQLite を使うため)と `github.com/okinjp/fediprobe`(サーバーの API・ログイン方式の判定)の2つだけ。それ以外は標準ライブラリ。fediprobe は同じ作者のモジュールで、依存を持たない。
- 新しい依存を足す前に: 標準ライブラリで書けないか検討する。足す場合は理由を PR に書き、この表と THIRD_PARTY_LICENSES.md を更新する。
- バージョンは公開から 14 日以上経ったものを選ぶ(乗っ取り・悪意あるリリースの検出待ち)。v1.63.0 は 2026-11-22 公開のため見送り、v1.62.0 を採用。同じ作者の fediprobe は例外で、タグを切った時点で内容を確かめているため、14 日の待ちは置かない。
- `go.sum` を必ずコミットし、CI で `go mod verify` を実行する。GOPROXY / GOSUMDB は既定(proxy.golang.org / sum.golang.org)のまま変えない。
- CI では `govulncheck` を毎回実行する。GitHub Actions を使う場合は `uses:` をタグではなくコミット SHA で固定する。
- リリースは `CGO_ENABLED=0 go build -trimpath` で再現可能にビルドし、SHA-256 を公開する。
- API キーは設定ファイルに書かず、環境変数名だけを書く(`api_key_env`)。利用者のトークン(Misskey・Mastodon 系)と OAuth の client_secret は AES-256-GCM で暗号化して保存する。
- ログイン時の入力の解釈とサーバー判定は fediprobe に任せ、`internal/signin` は fedisum が使えるログイン方式を選ぶ薄い変換層だけを持つ。fedisum 自身の接続を守る `internal/netguard` は残す。非公開アドレスの範囲は fediprobe の `spec/addresses.json` と揃え、両側のテストで縛る。
