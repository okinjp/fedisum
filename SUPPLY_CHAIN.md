# 依存とサプライチェーンの方針

- 直接依存は `modernc.org/sqlite` の1つだけ(CGO なしで SQLite を使うため)。それ以外は標準ライブラリ。
- 新しい依存を足す前に: 標準ライブラリで書けないか検討する。足す場合は理由を PR に書き、この表と THIRD_PARTY_LICENSES.md を更新する。
- バージョンは公開から 14 日以上経ったものを選ぶ(乗っ取り・悪意あるリリースの検出待ち)。v1.63.0 は 2026-11-22 公開のため見送り、v1.62.0 を採用。
- `go.sum` を必ずコミットし、CI で `go mod verify` を実行する。GOPROXY / GOSUMDB は既定(proxy.golang.org / sum.golang.org)のまま変えない。
- CI では `govulncheck` を毎回実行する。GitHub Actions を使う場合は `uses:` をタグではなくコミット SHA で固定する。
- リリースは `CGO_ENABLED=0 go build -trimpath` で再現可能にビルドし、SHA-256 を公開する。
- API キーは設定ファイルに書かず、環境変数名だけを書く(`api_key_env`)。利用者のトークン(Misskey・Mastodon 系)と OAuth の client_secret は AES-256-GCM で暗号化して保存する。
- 同じ作者の fediprobe(サーバーの API・ログイン方式の判定)も import しない。必要な部分(入力の解釈、判定の probe、非公開アドレスの範囲)は `internal/signin` と `internal/netguard` に書き、fediprobe の言語に依らない試験データ(`spec/inputs.json`・`hosts.json`・`vectors/`)を `internal/signin/testdata/fediprobe/` に写してテストで回す。写した元のコミットは同じ場所の SOURCE.md に記録する。
