# 引き継ぎメモ (2026-12-06、てんぷろん)

他のAIがトークン切れで停止したため、戻ってくるまで てんぷろん が引き継ぐ。
作業は main を直接触らず、専用ブランチで行う。

## 状態

- GitLab 上の main は `ffeff3b` でクリーン。未コミット・未push の作業は
  リポジトリ内には無い
- **向こうの手元に未push の作業がある** (おき経由の情報):
  Mastodon API サポート。その一部は fediprobe の仕様確定待ちだった

## 注意: 未push分は再実装しない

未push の差分がこちらに届く前に Mastodon API サポートを書き始めると、
向こうが戻ったときに差分が衝突する。だからこの件は:

- 未push差分が push されるか、おき経由で渡されるまでは着手しない
- 待ち条件だった fediprobe 側の仕様確定は済んだ (schema 1 確定、
  fediprobe リポジトリの HANDOVER.md 参照)。残る待ちは差分そのものだけ

## fedisum 本体に残っている明記された未実装 (README「未実装」節)

- 実サーバーでの確認: passive (users/following の FORBIDDEN、リモート依頼者の
  カバー率、users/notes のページングと新しい順の打ち切り)、
  リノートミュート・チャンネルミュートの反映
- MySQL の実 DB での確認 (export の CONSISTENT SNAPSHOT・import・rekey・
  freeze は SQLite でのみ確認済み)
- passive: AI 学習拒否フラグでの著者除外 (API では判定不可と判明済み)

これらは Mastodon 件とは別枠で、着手するかどうかは おき と相談して決める。
