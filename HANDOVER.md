# 引き継ぎメモ (てんぷろん、最終更新 2026-12-06 夜)

他のAIがトークン切れで停止したため、戻ってくるまで てんぷろん が引き継いだ。
2026-12-06 夜に元のAIへ戻すため最終整理した。作業は main を直接触らず
専用ブランチで行い、全ブランチ push 済み・リモート一致を確認済み
(統合試験用ローカルブランチだけ意図的に未push)。
最初に読むのはこのファイルと、合流させるブランチの設計メモ。

> **2026-12-07 追記(合流後)**: tenpu/* は全て main に合流し push 済み。
> 以下は引き継ぎ時点の記録として残す(ハッシュやブランチ状態はその時点のもの)。
> 現在の仕様・設定は README / UPGRADING / docs/ を正とする。
> 判断待ちのうち決着したものは「判断待ち事項」に印を付けた。

## 状態

- (2026-12-06 20:37 追記) 下の3コミットは main に push 済み
  (origin/main=0a0043c)。その上に tenpu/* を推奨順で合流した
- 合流時の追加修正: internal/mastodon にも netguard (SSRF ガード、
  allow_private_hosts) を適用。TestZatsuSideCard を「匿名は 401 で
  カードも共有リンクも出ない」期待へ書き換え。ログイン入力は fedisum 内
  実装+fediprobe spec/inputs.json を共通ベクタに (fediprobe は import
  しない、おき決定)

## Mastodon 読み取りの3コミット (要約の転記、push 済み)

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

2026-12-06 の検証 (tenpu/verification) で大部分は確認・対処済みに
なった。残りは次の通り。

- 実サーバーでの確認の残り: リモート依頼者のカバー率 (bot アカウントと
  他人の依頼が要る)、リノートミュート・チャンネルミュートの実際の反映
  (疎通は確認済み、反映ロジックは既存テストで確認済み)
- MySQL / PostgreSQL の実 DB 確認は実施済みで、見つかった問題も
  tenpu/mysql-fixes で修正済み。残るのはバイナリ設定での DSN 接続
  (ドライバ非同梱のため未対応、store.OpenDB 経由のみ)
- passive: AI 学習拒否フラグでの著者除外 (API では判定不可と判明済み。
  効くのは #nobot のみ、と about に明記済み)

## ブランチ一覧 (2026-12-06 夜時点、全て push 済み)

統合ブランチは作らず別々に保持する決定 (おき)。手元で実マージした
統合試験は通過済み (下記)。main は `ffeff3b` のまま直接触っていない。

- `tenpu/handover`: この引き継ぎメモ
- `tenpu/zatsu-matome` (`9b69eca`): 雑まとめ第2版+目次後・折りたたみ
  追従スタック。素材は公開・ホームのみ、CW ノートは見出し含め除外、
  著者名・メンションを入れない。大盛り一杯/小鉢三つ、ON/OFF 設定あり。
  DB スキーマ変更なし (result_json に保存)。このブランチにも
  HANDOVER.md があり、合流時は両方の節を残す形で解消する
- `tenpu/summary-ui-design` (`ad7e119`): zatsu-matome から分岐
  (雑まとめを含む)。まとめページUI整理を実装済み (メタ情報の表化、
  対象外1行、削除の折りたたみ、passive箇条書き3点、説明は about
  一本化+トップ重要事項3点)
- `tenpu/unregister-ui` (`38c7c38`): 登録解除カードの文言分離
- `tenpu/login-ui-design` (`8c2d8af`): ログインUI設計案のみ、実装未着手
  (おきの決定反映済み。パーサは fediprobe の ParseInput を使う。
  gate 文言・スクショはログイン必須化前の前提なので実装時に読み直す)
- `tenpu/body-cache-design` (`df30068`): 本文キャッシュ方針のみ
  (docs/BODY_CACHE_POLICY.md)、実装未着手。公開・ホームのみ書き込み、
  正規化テキストのみ、TTL24時間スライド+上限7日、バックアップ除外、
  要約専用。素材の選び方は毎回取得+screening で決め、キャッシュは
  選ばれたノートIDの本文を引くだけ (列挙経路を作らない)
- `tenpu/security-design` (`aad5923`): セキュリティ設計
  (docs/SECURITY_DESIGN.md) と実装済み。まとめページは全部持ち主
  ログイン必須に統一、SSRF ガードは fedisum 内に標準ライブラリで実装
  (fediprobe は import しない。SUPPLY_CHAIN 方針)、
  allow_private_hosts 設定、about に #nobot/preventAiLearning 明記
- `tenpu/verification` (`6291d2b`): passive実サーバー (みおきー) と
  MySQL実DB (MariaDB 11.4 / MySQL 8.4) の検証記録
  (docs/VERIFICATION.md、実装変更なし)。Cheripia では
  followingVisibility が users/following で強制されず passive の
  断りが発動しなかった。MySQL の問題3件は mysql-fixes で修正済み
- `tenpu/postgres-dialect` (`4ba9ed5`): PostgreSQL 方言。MySQL と
  同じくドライバは同梱せず store.OpenDB 経由。Store.DB を方言を
  知るラッパ型にし、PG のときだけ送信直前に ?→$n と
  バッククォート→二重引用符を書き換える (呼び出し箇所は無変更)。
  実 PostgreSQL 16.2 で pgx stdlib / lib/pq 両方199チェック通過。
  Store.DB の型変更は組み込み側にコンパイル時の破壊的変更
- `tenpu/mysql-fixes` (`3e8c2fe`): MySQL検証3件の修正。
  **tenpu/postgres-dialect の上に積んだ形**で合流はその後。
  デッドロックは索引追加+1213/1205リトライ、同時Migrateの
  1061無視、長文列は方言別型 (MySQL MEDIUMTEXT / 他 TEXT)
  +既存DB移行。MariaDB/MySQL/PG 実機検証済み
- `tenpu/passive-visibility-design` (`0c31c7d`): passive と
  followingVisibility の設計+実装済み。おきの決定「設定値を
  尊重する」: public でない依頼者にはサーバーが一覧を返しても
  使わず断る (開始時+stepFollowing 再確認の二段構え、取得失敗は
  fail closed)
- `tenpu/llm-parallel-design` (`d1c72a3`): LLM並行利用・取得抽象化・
  モデル割り振りの設計検討のみ、実装なし
  (docs/LLM_PARALLEL_DESIGN.md、docs/MODEL_ASSIGNMENT_DESIGN.md)。
  現行は1プロセスで最大1件 in-flight。推奨は混合案C
  (map は Mistral、reduce は 14b 主・Groq 120b 控え) を全モデル
  常時参加で回す形。設定項目は増やさず導出・自動判定に寄せる
  複雑さ対策まで含む。おきの判断待ち多数 (下記)
- `tenpu/config-check` (`876065d`): `fedisum check` 設定検証コマンド
  (未知キー検出・実効設定表示・効かない設定の警告、-strict)。
  main から分岐、実装済み・テスト全通過。統合試験の後で作ったため
  全ブランチ統合試験には含まれていない (cmd/config/README を触るので
  README で競合し得る)

### 統合試験の結果と推奨合流順序

2026-12-06 夕方、全ブランチ (config-check を除く) をローカル
`tenpu/integration-test-20261206-local` (HEAD `ce42dc5`、pushなし)
へ実マージし、全14パッケージ `go test ./...` と `go vet ./...` 通過。
推奨合流順序は mysql-fixes (postgres-dialect 含む) → security-design
→ passive-visibility-design → summary-ui-design (zatsu 含む) →
unregister-ui → docs系 (login-ui → body-cache → verification →
handover)。土台の大きいものから、docs は最後。

- テキスト競合は合計4ファイル5箇所で小さい (テスト2ファイルは両方
  残す、unregister-ui の index.html 2箇所、HANDOVER.md add/add は
  両方の節を残す)。about.html は自動マージされ問題なし
- 意味の競合は1件: `TestZatsuSideCard` が「匿名でもカードが見える」
  前提でログイン必須化と衝突する。統合時に「匿名は401ゲートで
  カードも共有リンクも出ない」期待へ書き換える (単体ブランチでは
  直せない)
- 合流後はこのブランチ一覧の節自体が役目を終えるので、残すか畳むか
  編集判断が要る

### fediprobe

- `tenpu/input-parser`: ParseInput / Input::parse 実装
  (spec/inputs.json 27ケース、Go/PHP両対応)。Resolve の
  ホストのみ契約は不変、http は Scheme で返しアプリが判断
- `tenpu/handover-verify`: HANDOVER + PHP CurlTransport の
  名前解決順序修正 + 入力パーサ検討メモ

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

## 設計メモの索引

決定済み (方針が決まって実装済み、または実装待ち):
- `docs/SECURITY_DESIGN.md` (security-design): ログイン必須化・
  SSRF・学習拒否フラグ。実装済み
- `docs/PASSIVE_VISIBILITY_DESIGN.md` (passive-visibility-design):
  設定値を尊重する。実装済み
- `docs/BODY_CACHE_POLICY.md` (body-cache-design): 本文キャッシュ
  方針。決定済み、実装未着手
- `docs/ui/SUMMARY_UI_PROPOSAL.md` (summary-ui-design): 実装済み
- `docs/zatsu/ZATSU_EXPLORE.md` (zatsu-matome): 探索記録、実装済み
- `docs/VERIFICATION.md` (verification): 日付付き検証記録。そのまま
  残してよい (対処済み事項はこのメモ側に注記済み)

判断待ち (設計案まで):
- `docs/ui/LOGIN_UI_PROPOSAL.md` (login-ui-design): 画面には
  `@user@host` だけ書き、受理は ParseInput。細部は判断待ち (下記)
- `docs/LLM_PARALLEL_DESIGN.md` / `docs/MODEL_ASSIGNMENT_DESIGN.md`
  (llm-parallel-design): 並行化・取得抽象化+キャッシュ・
  Mistral/Groq 割り振り・設定の複雑さ対策。推奨案まで、実装未着手

## おきの決定事項 (2026-12-06)

- ブランチは別々に保持し、統合試験は手元で行う。main は直接触らない
- 雑まとめ: 機械的に文片を継ぐ形、素材は公開+ホーム、CW 除外、
  著者名・メンションなし、カードにホーム可視性が混ざる旨を明記して
  共有は本人判断、ボタンは「大盛り一杯」「小鉢三つ」、配置は目次の後
- 本文キャッシュ: 上記 BODY_CACHE_POLICY の通り。削除依頼は
  プライバシーポリシーの窓口で対応し、この実装固有のケアは足さない
- まとめページは全部持ち主ログイン必須 (秘密URLだけでは開けない)
- passive は followingVisibility の設定値を尊重して断る
- ログイン画面には `@user@host` だけ書き、https 以外は捨てる。
  エラー文言は「入力内容からあなたのサーバーを判別できませんでした」
  「あなたのサーバーは、対応していません」。前回ホストを初期値にし、
  ログインできたアカウントを数件残す方向
- Mistral と Groq の無料枠は一旦 fedisum 専用で全量使える前提で設計
- OpenCode 無料枠は fedisum に参加させない (アプリ内のみで API として
  使えない)。Go 契約も用途はコーディングエージェント前提で、
  fedisum の裏側に使うのはグレー。有料 Zen の DeepSeek は控え候補
- 設定項目は増やさず、導出・自動判定・プリセットに寄せる
  (他の人が使うときに難解にしない)

## 判断待ち事項

- Mistral 月次枠の Admin panel 確認 (日次容量が決まる。優先度高)
- ~~ministral-3b の参加可否~~ 決着 (2026-12-06 評価): reduce 不可、map も最後尾の控え程度。例の設定には入れない
- ~~並行化を既定で自動有効にしてよいか~~ 決着: `parallel` 省略で自動 (1ステップ最大 6、プロバイダごと最大 4)。59ce018
- 例の設定のモデル構成 決着 (2026-12-06〜07 評価): map 14b → 8b → qwen → 20b、
  reduce 14b → 120b(reasoning_effort low)→ 8b → qwen。nemo は外した
- ログインUIの細部 (端末ごとトークン+セッション管理画面に一本化、cookie 案は作らない): 保持件数、cookie 署名要否、共有PCでの可視性、
  ログアウト/登録解除時の削除、エラー戻しのフェーズ整理
- 本文キャッシュの実装着手と、利用者ごとに違う本文を返す実装が
  あるかの調査 (汚染対策はその結果で決める)
- Cheripia 側の followingVisibility 未強制の扱い (みおきーの運用・
  上流報告。followersVisibility 側は未確認)
- フォロー一覧キャッシュを持つか (原則持たない案)、取得ゲートの
  既定値、structured outputs 等のプロバイダ固有機能の範囲
- OpenCode Zen 有料 DeepSeek を控えとして参加させるか
- daily の枠確保の形、日次予算追跡の形 (llm_state 拡張か別テーブルか)

## 検証環境の記録 (てんぷろんの手元)

リポジトリ外の検証環境で、再現が要るときの手がかり:
- MariaDB 11.4.12 / MySQL 8.4.13 / PostgreSQL 16.2 をローカルに
  立てて store の主要操作を回した (検証後にサーバー停止済み)。
  ハーネスはリポジトリ外で、ドライバは go.mod に入れていない
- ローカル Go SDK は go1.27.4、PHP は static 8.4.13
- XREA (s602) での fediprobe 検証と lab2 の状態は fediprobe 側の
  HANDOVER.md に記録
