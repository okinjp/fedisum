# 引き継ぎメモ (2026-12-06、てんぷろん)

他のAIがトークン切れで停止したため、戻ってくるまで てんぷろん が引き継ぐ。
作業は main を直接触らず、専用ブランチで行う。

## 状態

- GitLab 上の main は `ffeff3b` でクリーン
- 向こうの手元に未push のコミットが3つある (2026-12-06 おき経由で
  ハッシュと要約を受領。要約は下に転記)。差分そのものはまだ届いていない

## 未push コミット (要約の転記)

### b8ff443 — Reader 抽象化と通知の bot 必須化

- `internal/fedi`: Reader (Me / Home / Mentions / Authors、読み取り専用) と
  Page / Item 型。エラー判定 IsAuthError / IsTokenRevoked / RetryAfter を
  API 非依存に
- `internal/fedi/mkreader`: Misskey 実装。「最終ページ」の判定
  (allowPartial:false 前提) もここへ移動
- pipeline: fetching / mentions / screening が fedi.Reader 経由に。
  passive は bot クライアントをそのまま使う
- アプリ通知の廃止: notifications/create を削除。bot なしでは完了も遅延も
  通知しない。MiAuth は bot なしでも read:account だけ
- 文書: README に「利用者への通知には bot の設定が必要です」。spec も更新
- テスト: エラー判定、ページ組み立て、最終ページ判定を追加。
  e2e は「bot なしでは通知しない」に変更

### 7291b23 — Mastodon 読み取り (internal/mastodon、読み取り専用)

- 使うのは timelines/home、notifications?types[]=mention、
  verify_credentials、accounts?id[] (4.3以降)、accounts/:id
- ページ送りは Link ヘッダーの next。429 は Retry-After →
  X-RateLimit-Reset の順で待ち時間を決める
- 正規化 (norm.FromStatus):
  - HTML → テキストは新しい htmltext で (標準ライブラリのみ。
    省略表示のリンクも URL 全文に戻る)
  - ブーストは元の投稿に畳み、spoiler_text を CW、画像の説明を alt に
  - フィルター: hide は捨てる (期間判定には数える)。warn / blur は
    フィルター名を CW に
  - 公開範囲: unlisted・public_unlisted → home、private → followers、
    direct → specified。limited・mutual・不明は除外
  - kmyblue の login: include_home に従って要約し、含んだらページは
    本人ログインが必要
  - 反応数は favourites_count と emoji_reactions の合計
  - #nobot はプロフィールの HTML をテキストにしてから判定
- fedi/mdreader: 1ページ40件で、next が無ければ終端。作者の問い合わせは
  accounts?id[] を40件ずつ。404 などが返ったら1件ずつに切り替え、
  以後は一括の方を試さない
- 実機で確かめること (未確認として残っている):
  - Fedibird の emoji_reactions にお気に入りも含まれていて、
    二重に数えていないか
  - accounts?id[] に一度に渡せる件数 (公式に上限の記載がないので40にした)

### 0a0043c — DB・振り分け・feed_short・e2e

- DB: accounts.api (既定 misskey) と runs.feed_short を追加。既存の
  probe + ALTER 方式なので SQLite でも MySQL でもそのまま上がる
- 振り分け: api=mastodon のアカウントは mdreader、それ以外は mkreader。
  知らない api の値は設定エラーとして扱い、リトライしない
- 期間の頭まで届かないとき: ページの終端が期間の途中で来たら feed_short
  を立てる。stats.feed_from_ms には取れた中で一番古いノートの時刻を入れる
  (passive は対象外)。まとめページと Markdown 出力に
  「○時 より前のノートは、サーバーのホームタイムラインに残っていなかった
  ため含まれていません。」を出す。JSON では feed_from
- e2e (偽 Mastodon): 120分ぶんで終わるフィードに対して300分前から実行。
  確かめたこと: Link ヘッダーで3ページ読む / hide フィルターは除外 /
  limited は非公開として数える / ブーストを畳む / login を含むとページが
  本人限定になる / 言語は source.language / direct のメンションは非表示 /
  feed_from_ms / last_until が進む / Misskey クライアントは呼ばれない

### 残り (ログインまわり、fediprobe 待ちだったもの)

- OAuth ログイン (oauth_apps / oauth_states)
- ログイン欄
- 登録解除時の revoke
- Web 側のミュート取得は Misskey 専用のまま (Mastodon のアカウントは
  passive にならないので影響なし)

## てんぷろん側の判断 (2026-12-06)

- 待ち条件だった fediprobe の仕様確定は済んだ (schema 1 確定。
  Resolve が OAuth エンドポイントと PKCE 有無を返す。fediprobe の
  HANDOVER.md 参照)。残りのログインまわりは、その意味では着手可能
- ただしログインまわりは上記3コミット (特に accounts.api と fedi 抽象)
  の上に載る作業なので、**未push差分が届く前に main から書き始めない**。
  届いたら、その上にログインまわりを引き継ぐのが安全な順序
- 未push差分の受け取り方: 向こうが戻ったら push してもらうのが第一。
  それが難しい場合は patch / bundle の形で おき 経由で渡してもらえれば
  こちらで取り込める

## fedisum 本体に残っている明記された未実装 (README「未実装」節)

- 実サーバーでの確認: passive (users/following の FORBIDDEN、リモート
  依頼者のカバー率、users/notes のページングと新しい順の打ち切り)、
  リノートミュート・チャンネルミュートの反映
- MySQL の実 DB での確認 (export の CONSISTENT SNAPSHOT・import・
  rekey・freeze は SQLite でのみ確認済み)
- passive: AI 学習拒否フラグでの著者除外 (API では判定不可と判明済み)

## 2026-12-06 午後のブランチ一覧 (てんぷろん)

統合ブランチは作らず別々に保持する決定 (おき)。手元で実マージした
統合試験は通過済み (fedisum: zatsu+unregister+login-ui で go test
全通過 / fediprobe: input-parser+handover-verify で Go+PHP 1730
checks 全通過)。競合は fediprobe の検討メモ add/add のみで、
input-parser 側を取れば解決する。

### fedisum

- `tenpu/zatsu-matome`: 雑まとめ第2版+目次後配置。HANDOVER の
  上位集合もこちらにある
- `tenpu/summary-ui-design`: zatsu から分岐。まとめページUI整理を
  実装済み (メタ情報の表化、対象外1行、削除の折りたたみ、
  passive箇条書き3点、説明は about 一本化+トップ重要事項3点)。
  雑まとめは合流済み
- `tenpu/unregister-ui`: 登録解除カードの文言分離
- `tenpu/login-ui-design`: ログインUI設計案 (おきの決定反映済み。
  パーサは fediprobe の ParseInput を使う)
- `tenpu/body-cache-design`: 本文キャッシュ方針
  (docs/BODY_CACHE_POLICY.md)。公開・ホームのみ書き込み、
  TTL24時間スライド+上限7日、バックアップ除外、要約専用
- `tenpu/security-design`: セキュリティ設計
  (docs/SECURITY_DESIGN.md) と実装済み (ed28ae0)。まとめページは
  全部持ち主ログイン必須に統一、SSRF ガードは fedisum 内に
  標準ライブラリで実装 (fediprobe は import しない。
  SUPPLY_CHAIN 方針)、about に #nobot/preventAiLearning 明記。
  passive実サーバー/MySQL実DB確認は tenpu/verification に記録
- `tenpu/postgres-dialect`: PostgreSQL 方言 (4ba9ed5)。MySQL と
  同じくドライバは同梱せず store.OpenDB 経由。Store.DB を
  方言を知るラッパ型にし、PG のときだけ送信直前に ?→$n と
  バッククォート→二重引用符を書き換える (呼び出し箇所は
  無変更)。実 PostgreSQL 16.2 で pgx stdlib / lib/pq 両方
  199チェック通過。バイナリ設定での DSN 接続は未対応。
  Store.DB の型変更は組み込み側にコンパイル時の破壊的変更
- `tenpu/verification`: passive実サーバー (みおきー) と
  MySQL実DB (MariaDB 11.4 / MySQL 8.4) の検証記録
  (docs/VERIFICATION.md、実装変更なし)。Cheripia では
  followingVisibility が users/following で強制されず passive
  の断りが発動しない。MySQL の修正候補3件 (CreateRunOnce
  デッドロック1213、同時Migrate索引競合1061、TEXT 64KB上限。
  MEDIUMTEXT化は PG に無い型のため方言別スキーマ型が要る)
- `tenpu/passive-visibility-design`: passive と
  followingVisibility の設計検討+実装済み (0c31c7d)。
  おきの決定「設定値を尊重する」: public でない依頼者には
  サーバーが一覧を返しても使わず断る (二段構え判定)。
  security-design と about.html で合流競合の可能性
- `tenpu/mysql-fixes`: MySQL検証3件の修正 (3e8c2fe)。
  tenpu/postgres-dialect の上に積んだ形で合流はその後。
  デッドロックは索引追加+1213/1205リトライ、同時Migrateの
  1061無視、長文列は方言別型 (MySQL MEDIUMTEXT / 他 TEXT)
  +既存DB移行。MariaDB/MySQL/PG 実機検証済み

2026-12-06夕方の統合試験 (ローカル tenpu/integration-test-20261206-local、
pushなし): 全ブランチを mysql-fixes → security-design →
passive-visibility → summary-ui → unregister-ui → docs系 の順で
実マージし、全14パッケージ通過。テキスト競合は4ファイル5箇所で
小さい (about.html は自動マージ)。意味の競合は TestZatsuSideCard
の匿名表示前提のみで、統合時に期待を書き換える形。実合流も
この順序が推奨。
- `tenpu/llm-parallel-design`: LLM並行利用の設計検討
  (docs/LLM_PARALLEL_DESIGN.md、実装なし)。現行は1プロセスで
  最大1件in-flight。推奨はワーカープール→map並行+
  max_concurrency の段階分け。取得抽象化+キャッシュと
  Mistral/Groqモデル割り振りも同ブランチ
  (docs/MODEL_ASSIGNMENT_DESIGN.md、推奨は混合C案+
  控えをサイズ決定から外す見直し)。おきの判断待ち
- `tenpu/config-check`: `fedisum check` 設定検証コマンド
  (未知キー検出・実効設定表示・効かない設定の警告、-strict)。
  main から分岐、実装済み・テスト全通過

### fediprobe

- `tenpu/input-parser`: ParseInput / Input::parse 実装
  (spec/inputs.json 27ケース、Go/PHP両対応)。Resolve の
  ホストのみ契約は不変、http は Scheme で返しアプリが判断
- `tenpu/handover-verify`: HANDOVER + PHP CurlTransport の
  名前解決順序修正 + 入力パーサ検討メモ
