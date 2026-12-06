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

## tenpu/zatsu-matome ブランチ (2026-12-06、てんぷろん)

おき承認済み (作り方は案B=機械式、名称は「雑まとめ」) で、DESIGN_NOTES.md
2件目の実装。main (`ffeff3b`) から切った。内容:

- `internal/zatsu` (新規): 雑まとめ生成。本来のまとめと同じ素材集合
  (screening を通った included ノート) から文片を作り、run ID を
  シードに決定的にシャッフルして継ぎ合わせる。LLM は使わない
  - 素材は公開・ホームのみにさらに絞る。CW ノートは CW 文だけ
  - 文片は句読点・助詞境界の簡易分割 (2〜24字)
  - 安全: `@`・`＠` を含む文片、URL を含む文片、著者の acct と
    ユーザ名を含む文片は捨てる。素材が文片6個未満なら作らない
- `internal/pipeline`: `Result` に `Zatsu` (`zatsu,omitempty`) を追加し、
  `finish()` で included ノートから生成して result_json に保存する。
  **DB スキーマ変更なし** (result_json は JSON ブロブのため)。
  `Redo` でも同じシード・同じ素材なので同じ文が再生成される
- `internal/web/templates/summary.html`: 末尾 (メンション節の後、
  メインカラム内) に `<details>` の折りたたみ「雑まとめ(おふざけ)」を
  追加。おふざけであることと、著者名・メンション・URL を含まない旨を
  明記。bot DM・毎日のまとめ文面・ダウンロード (md/json) には混ぜない
  (export は別の構造体から作るため自動的に対象外)
- テスト: `internal/zatsu/zatsu_test.go` (決定性・メンション/著者/URL
  除外・CW 本文の非混入・followers 除外・素材不足) と
  `internal/web/zatsu_test.go` (節の表示/非表示)。全パッケージ通過

### 未push 3コミットと合流したときの注意

- `finish()` は b8ff443 (Reader 抽象化) でも触られる可能性が高い。
  衝突したら、向こうの finish に「included ノートの収集」と
  `res.Zatsu = zatsu.FromNotes(included, r.ID)` の2箇所を移せばよい
- 7291b23 (Mastodon 対応) の norm.FromStatus が作る NormNote でも
  そのまま動く想定 (Vis が public/home のものだけ素材になる。
  Mastodon の CW は spoiler_text → CW 扱いなので見出しだけになる)。
  ただし Mastodon ノートの Text にメンション (@user@host) が
  含まれる場合、文片ごと捨てるので素材は減る (安全側)
- 0a0043c の runs.feed_short 等とは無関係。DB 変更なし

### 雑まとめの長さ・サイド表示・共有の探索 (2026-12-06 追記)

おきの懸念 (長さ・数の見当が付かない) と追加案 (ON にすると
まとめのサイドに出て、共有できる) への探索を
`docs/zatsu/ZATSU_EXPLORE.md` にまとめた。要点: fastnews 実物の
中央値は102字で、現行「文片16個」は実素材換算で約200字と長く、
1個・目標約100字 (文片24字まで) が推し。サイド表示+共有の
モック (デスクトップ/モバイル) 付き。共有を入れると素材を
公開のみに絞るか、ON/OFF を表示だけに効かせるか等の判断が要る。
実装はまだしていない。

### 雑まとめ 第2版 (2026-12-06、おき承認で実装)

探索 (`docs/zatsu/ZATSU_EXPLORE.md`) の結果を受けて作り直した:

- 生成: 文片上限24字のまま目標文字数で止める。大盛り一杯
  (約100字×1) と小鉢三つ (約60字×3) の両方を、同じシャッフル
  済み文片プールから重ねずに作る。`Result.Zatsu` (大盛り) +
  `Result.ZatsuShorts` (小鉢) に保存。旧結果 (Zatsu のみ) も読める。
- 素材: 公開+ホームのまま (ホームはプロフィールから読めるため、
  カードに「ホーム可視性の文片も混ざります」と明記して共有は
  本人判断)。CW ノートは見出しも含めて素材から除外に変更。
- 表示: メイン末尾の折りたたみから、サイド列の目次の後のカードへ。
  目次と雑まとめはどちらも折りたたみカード (初期は開) で、
  まとめて sticky 追従する (最大高さ+内部スクロール付き)。
  スマホでは本文・メンションの後、削除期限の前に来る。
  タイトルは「雑まとめ」のみ ((おふざけ) は付けない)。
  大盛り一杯 / 小鉢三つ はセグメント型リンクで切り替え
  (`?zatsu=long|short`、JSなし)。
- ON/OFF: `accounts.settings_json` の `{"zatsu":bool,
  "zatsu_mode":"long"|"short"}`。生成は常時、表示と共有だけ
  ON で開く (passive・過去のまとめにも出せる)。設定フォームは
  トップページの「毎日のまとめ」の下。
- 共有: 本人ログイン中だけ、各文に「投稿」リンク
  (`https://{host}/share?text=雑まとめ: …&visibility=home`) と
  コピー用テキスト。まとめページの URL は入れない。
- 合流時の注意は従来通り `finish()` の2箇所
  (included 収集と `res.Zatsu, res.ZatsuShorts = ...`)。
