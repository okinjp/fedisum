# 更新の手順と注意 (UPGRADING)

fedisum を新しい版に入れ替えるときの手順と、版ごとの利用者向けの変更点です。

## 更新の手順

1. **バックアップを取る**(下記)。ダウングレードには対応していないので、戻すときはこのバックアップを使います
2. 新しいバイナリで、何が行われるかを確かめる(何も書き込みません)

   ```sh
   ./fedisum migrate -config fedisum.json -dry-run
   ```

3. `serve` / cron の `work` を止め、バイナリを入れ替えて `./fedisum migrate -config fedisum.json` を実行する
   (`serve` / `work` も起動時に同じ処理を自動で行うので、省いても構いません。明示的に実行すると結果が表示されます)
4. `serve` / `work` を起動する

### バックアップ

- **SQLite**: サーバー(`serve` と cron の `work`)を止めてから、DB ファイルと、あれば同じ場所の `-wal` / `-shm` ファイルを**まとめて**コピーします(例: `fedisum.db`、`fedisum.db-wal`、`fedisum.db-shm`)。WAL モードなので、本体だけのコピーでは直近の書き込みが欠けます。止められない場合は `sqlite3 fedisum.db ".backup backup.db"` で取ります
- **MySQL**: `mysqldump --single-transaction --routines データベース名 > backup.sql`
- **PostgreSQL**: `pg_dump -Fc データベース名 > backup.dump`
- 別の手段として `fedisum export -o backup.jsonl.gz` でも全体を書き出せます(ログイン中のセッションと凍結フラグは含まれません。詳しくは README「サーバーの引っ越し」)

戻すときは、新しい版を止めてからバックアップを元の場所に戻し(SQLite は `-wal` / `-shm` も含めて置き換え、バックアップに無かった `-wal` / `-shm` は消す)、古い版で起動します。

## スキーマの版(`fedisum migrate`)

DB の表 `schema_meta` にスキーマの版が1行で記録されます。

- 版 1 が基線(baseline)です。版の記録が無い DB(この仕組みより前のどの版で作った DB でも、空の DB でも)には、従来どおりの更新処理(列の追加、表の作成と削除、索引など)をまとめて行ったうえで版 1 を記録します
- 以降の変更は版 2、3… の順番付きの段階として追加され、DB の版より新しいものだけが一度ずつ実行されます
- DB の版がバイナリの知る版より新しい場合(新しい fedisum で更新した DB を古い fedisum で開いた場合)、起動を拒否します。バックアップから戻すか、新しい版を使ってください。ただし版の記録より前の fedisum(〜2026-12-06 のもの)はこの確認を持たないので、更新後の DB を古いバイナリで開かないでください
- 複数のプロセス(`serve` と cron の `work` など)が同時に起動しても、各段階は一度だけ実行され、版が戻ることはありません

`fedisum migrate -dry-run` の表示例(版の記録が無い DB):

```
database: fedisum.db (sqlite)
schema version: none recorded (empty, or from before schema versions)
target version: 5
baseline: yes (create or upgrade the schema to version 1)
steps: 2 per-device tokens and Mastodon OAuth, 3 remove passive mode, 4 api tokens, 5 multi-source runs (ltl/both/group foundation)
dry run: nothing written
```

- `schema version` が DB の現在の版、`target version` がこのバイナリの版です
- `baseline: yes` なら基線の処理が、`steps:` に並んだ段階が、この順に実行されます
- DB ファイルが無い場合は「作成される」とだけ表示し、ファイルを作りません
- DB の版のほうが新しい場合はエラーを表示して終了コード 1 になります
- `fedisum check` は設定の検証専用で DB を開かないので、このバイナリの版だけを表示します(DB の版は `migrate -dry-run` で見ます)

PHP 版も同じ `schema_meta` 表と版番号を共有する方針です(同じ番号は両方で同じ変更を意味します)。

## リソースの上限(2026-12-08、ブランチ fix/leaks)

スキーマの変更はありません。設定項目も増えません(すべて固定値)。挙動が変わる点:

- **HTTP のタイムアウト**: 本文込みの読み取り 30 秒、応答の書き込み 60 秒、keep-alive のアイドル 60 秒、ヘッダー 64 KiB。前段のプロキシ(nginx・Cloudflare など)がこれより長く接続を保つ設定でも、fedisum 側で切ります
- **フォームの本文は 64 KiB まで**(超えると 413)。`multipart/form-data` の POST は 415 になります(fedisum の画面はどれも使っていません)
- **`POST /login` は IP ごとに 1 分 20 回まで**(429)。プロキシ越しなのに `web.client_ip_header` を設定していないと、全員がプロキシの IP として数えられるので、まとめて制限にかかります。アクセスログの `ip` がプロキシの IP になっている場合は設定してください
- **未完了のログインは種類ごとに 5000 件まで**。上限に達すると、期限切れ(15 分・10 分)が消えるまで新しいログインは 503(案内文)になります
- **`oauth_apps` の掃除**: アカウント・進行中のログイン・取り消し待ちのトークンのどれも無いホストへのアプリ登録は、登録から 30 日で消えます。次にそのホストからログインがあれば、自動で登録し直します(管理者に見える変化は、そのサーバーのアプリ一覧に fedisum が改めて登録されることだけ)
- **外部サーバーのエラー文**は `runs.error` と info 以上のログで 200 文字に切ります(`runs.error` 全体は 500 文字まで)。全文が必要な調査では `log_level` を `debug` にしてください(4 KiB まで出ます)
- **SQLite**: 接続時に `journal_size_limit` を 64 MiB にし、10 分ごとの掃除のあと `wal_checkpoint(TRUNCATE)` を実行します。`-wal` ファイルは通常 0 に戻ります。長い export の最中は進まないことがあり(警告は出ません)、次の掃除で再試行します。`checkpoint` が読み取りを待つ間(最長 5 秒)、その回の work ループが止まります

## v0.2.0 までの利用者向けの変更点

2026-12-05 時点の版(`1a75ece`)から更新する場合に、利用者と運営者が気づく変更です。DB はそのまま上がります(既存アカウントは Misskey の読み取りのまま、既存のまとめもそのまま読めます)。

- **まとめページはすべて持ち主のログインが必要**になりました。秘密 URL を知っていても、持ち主本人としてログインしていなければ表示されません。以前に他の人へ配ったまとめのリンクは、その人には 401(ログインを求める画面)になります
- **利用者への完了通知には bot の設定が必要**になりました。アプリ通知(`notifications/create`)は廃止し、MiAuth で求める権限は読み取りだけになりました。bot が無い構成では完了も遅延も通知されないので、まとめは Web で見てもらう形になります(README「権限」)
- 更新後、**再ログインを求められる場合があります**。ブラウザに残っているログイン(クッキー)のセッションが期限切れ・削除済みのときや、更新に合わせて `FEDISUM_SECRET` を入れ替えたときなどです。もう一度ログインすれば元のアカウントのまま使えます
- **組み込み利用者向け(Go から `internal/store` を使っている場合)**: `Store.DB` の型が `*sql.DB` から方言を知るラッパ `*store.DB` に変わりました(コンパイル時の破壊的変更)。`Store` は `store.Open` / `store.OpenDB` で作ってください。生の `*sql.DB` は `Store.DB.SQLDB()` で取れます(その経路の SQL は方言の書き換えを通りません)。PostgreSQL 方言も `store.OpenDB` で使えます(ドライバは同梱しません)
- **Mastodon の読み取りに対応**しました(ホームタイムラインの取得と要約。DB の `accounts.api` で振り分け、既存アカウントは `misskey`)。Web からの Mastodon ログイン(OAuth)は下の「スキーマ版 2」で入りました

## スキーマ版 2: Mastodon 系のログインと端末ごとのトークン(2026-12-07)

**DB のスキーマが版 2 に上がります**(`fedisum migrate -dry-run` に `steps: 2 per-device tokens and Mastodon OAuth`)。設定項目の追加はありません。

- 追加される表: `account_tokens`(端末ごとのトークン)、`token_revocations`(取り消し待ちのトークン)、`oauth_apps`(Mastodon 系サーバーへのアプリ登録)、`oauth_states`(OAuth の途中、10分)。`web_sessions` に `token_id` 列と索引
- 既存の各アカウントのトークン(`accounts.token_enc`)は「端末なし」のトークンとして `account_tokens` に1行ずつ写します。既存のログイン中のセッションはそのまま使え、次にトップページなどを開いたときに、そのブラウザの端末に結び付きます
- 段階は冪等です(MySQL で途中で止まっても、再実行で続きから)。SQLite・MySQL・PostgreSQL の3方言に対応しています
- **切り戻し**: 版 1 のバイナリは版 2 の DB を「新しすぎる」として起動しません。戻すときは更新前のバックアップを使ってください。`accounts.token_enc` には最後に成功したトークンを書き続けているので、やむを得ず `schema_meta.version` を 1 に書き換えて旧版で動かした場合も、旧版はそのトークンで読めます(追加の表と列は旧版からは使われません)。ただしその状態から再び版 2 に上げると、旧版の間に取り直したトークンは端末ごとのトークンに入らないため、利用者に再ログインしてもらう必要があります(古い端末トークンがすべて無効になっていると、登録が削除されることがあります)
- `fedisum export` は新しい表のうち `account_tokens`・`token_revocations`・`oauth_apps` を運びます(`oauth_states` は運びません)。版 1 で作ったエクスポートを読み込んだ場合は、`accounts.token_enc` が最初の実行時に「端末なし」のトークンになります
- `fedisum rekey` は新しい暗号化列(`account_tokens.token_enc`、`token_revocations.token_enc`、`oauth_apps.client_secret_enc`、`oauth_states.verifier_enc`)も再暗号化します

利用者と運営者が気づく変更:

- **ログイン欄は `@user@host` を入れる形**になり、Misskey 系(MiAuth)と Mastodon 系(OAuth)を自動で見分けます。`http://` で始まる入力は受け付けません。判別できないときと対応していないときは、それぞれ決まった文言を出します(README「ログイン」)
- **ログインは端末ごと**になりました。トップの「ログイン中の端末」(`/sessions`)で一覧と終了ができます。**ログアウトすると、その端末のトークンをサーバー側でも取り消します**(アカウントの最後の1つは毎日のまとめのために残します)。同じ端末で再ログインしたときの古いトークンは 10 分後に取り消します
- bot がある構成では、**新しい端末からログインしたときに bot からダイレクト投稿で知らせます**
- **登録解除でトークンをサーバー側でも取り消します**。Misskey は develop にある自己失効 API(`i/revoke-token`)を使うため、リリース版では取り消せずに諦める場合があります(その場合は従来どおり、利用者がサーバーの設定から取り消せます)
- トークンが 401 で拒否されたとき、以前はすぐ登録を削除していましたが、**ほかの端末のトークンが残っていればそちらで続けます**。全部が無効になったときだけ、bot から一度知らせて登録を削除します(文面が「連携が切れたため、まとめを止めて登録データを削除しました」に変わりました)
- Mastodon 系サーバーには、最初のログイン時に `app_name` の名前でアプリを登録します(リダイレクト先は `{base_url}/oauth/callback`)。`base_url` を変えると、次のログイン時に登録し直します

## スキーマ版 3: passive(簡易モード)の廃止(2026-12-08)

**DB のスキーマが版 3 に上がります**(`fedisum migrate -dry-run` に `steps: 3 remove passive mode`)。未登録の人向けに bot のトークンでフォロー先のノートを集める passive モードを廃止しました。未登録の人には登録リンクだけを返します。

- 移行で消えるもの: `passive_users` と `run_followees` の表、passive の run(まとめ・実行中とも。配信待ちで `active_key` を掴んでいるものも含む)とその中間データ、`accounts.filters_json` / `filters_ms`(保存していたミュート・ブロックの一覧)、`runs.mode` 列。登録済みアカウントのまとめと設定はそのまま残ります
- 設定キー `bot.passive` / `bot.max_following` / `bot.passive_lang` は廃止です。設定ファイルに残っていても読み込みは通り、`fedisum check` が「無視される」警告を出します
- MiAuth で求める権限は `read:account` だけになりました。既存のトークンに付いている `read:mutes` / `read:blocks` / `read:channels` は、再ログインかサーバー側での取り消しまで残ります(fedisum は使いません)
- `fedisum export` の形式が版 2 になりました。**版 1 のエクスポート(この版より前で作ったもの)は読み込めません**(passive の表と列を含むため)。引っ越しの前に、更新後の版で書き出し直してください
- 段階は冪等です(MySQL で途中で止まっても、再実行で続きから)。SQLite・MySQL・PostgreSQL の3方言に対応しています
- **切り戻し**: 版 2 のバイナリは版 3 の DB を「新しすぎる」として起動しません。戻すときは更新前のバックアップを使ってください

## スキーマ版 4: 利用者向け API(2026-12-08)

**DB のスキーマが版 4 に上がります**(`fedisum migrate -dry-run` に `steps: 4 api tokens`)。自分のまとめをスクリプトから取得できる読み取り専用 API と、その個人用トークンの管理画面(`/tokens`、トップのアカウント欄から)が入ります。設定項目の追加はありません。設計は `docs/API_DESIGN.md`。

- 追加される表: `api_tokens`(名前・トークンの SHA-256 ハッシュ・先頭数文字・スコープ・期限・最終使用時刻・失効時刻)。トークンの平文は発行直後の画面で1回だけ表示し、サーバーには保存しません
- `fedisum export` の形式が版 3 になりました。**版 2 のエクスポート(この版より前で作ったもの)は読み込めません**。引っ越しの前に、更新後の版で書き出し直してください
- export には `api_tokens` も含まれます(ハッシュとメタデータのみ)。引っ越し先でも同じトークンがそのまま使えます。その代わり、**export ファイルは認証情報のハッシュを含むファイルとして、秘密として保管してください**。漏れた export から復旧する場合は `fedisum import -skip-api-tokens` でトークンを取り込まない選択ができます
- 段階は冪等です(MySQL で途中で止まっても、再実行で続きから)。SQLite・MySQL・PostgreSQL の3方言に対応しています
- **切り戻し**: 版 3 のバイナリは版 4 の DB を「新しすぎる」として起動しません。戻すときは更新前のバックアップを使ってください

## スキーマ版 5: 複数ソース run の土台(2026-12-08)

**DB のスキーマが版 5 に上がります**(`fedisum migrate -dry-run` に `steps: 5 multi-source runs (ltl/both/group foundation)`)。ローカルタイムライン・両方合体・グループ機能に共通する土台です。設定項目の追加はありません。設計は `docs/COMMON_COMPONENTS_DESIGN.md`、`docs/LTL_DESIGN.md`。

- まとめ対象にローカルタイムラインとホーム＋ローカル合体が増えます。手動の合体は1日の上限を2回分使い、毎日のまとめも対象を3モードから選べます(合体の毎日は無料分に加えて1回分を使い、設定時点で予約します。詳しくは README「毎日のまとめ」)

- 追加される表: `run_sources`(取得元ごとの cursor・状態・統計。単体 run でも1行)、`groups` / `group_members`(グループ機能用。この版では未使用。1アカウントは1グループまで)
- 追加される列: `runs.target`(まとめ対象。既存 run は `htl`)と `runs.group_id`、`run_notes.source_key`(取得元。既存のタイムラインノートは `htl`、メンションは空)、`run_quota.weight` / `kind`(1日の上限は weight の合計で数えます。既存行は `weight = counted`、`kind = 'run'`)
- `run_notes` の主キーが `(run_id, note_id, kind)` から `(run_id, source_key, note_id, kind)` に作り直されます(別サーバーのノート ID 衝突対策)。対象は実行中 run の中間データだけなので小さい移行です。SQLite は表のコピー、MySQL / PostgreSQL は主キーの付け替えで行います
- `fedisum export` の形式が版 4 になりました。**版 3 のエクスポート(この版より前で作ったもの)も読み込めます**(足りない表は空、列は既定値で読み、`source_key` と `weight` は移行と同じ規則で補います)。版 2 以前は従来どおり読み込めません
- 段階は冪等です(MySQL で途中で止まっても、再実行で続きから)。SQLite・MySQL・PostgreSQL の3方言に対応しています(MySQL / PostgreSQL の実 DB での版 5 移行は未確認です)
- **切り戻し**: 版 4 のバイナリは版 5 の DB を「新しすぎる」として起動しません。戻すときは更新前のバックアップを使ってください

## LLM のサイズ決定と並行化(2026-12-06)

DB の変更はありません(スキーマの版は 1 のまま)。設定ファイルもそのまま読めますが、次の挙動が変わります。

- **チャンクと reduce 入力の大きさは、その段階を担う「先頭」のプロバイダで決まる**ようになりました(以前は担当プロバイダ全体の最小値)。先頭は `providers` の並びで最初の、`use_when_wait_over_sec` の付いていないプロバイダです。チェーンの途中に小さい枠のプロバイダ(Groq など)を置いても、全体のチャンクがその大きさに縮むことはなくなりました。小さいプロバイダは、入らない要求には使われず、先頭に合うプロバイダが埋まっているときにチャンクを割った小さい側を受け持ちます。**一番大きな仕事をさせたいプロバイダを先頭に置いてください**(先頭より入力枠が2倍以上大きいプロバイダが後ろにあると `fedisum check` が警告します)
- **map は複数のチャンクを同時に送る**ようになりました。同時数は設定ではなくプロバイダ構成から決まり(rpm/tpm のあるプロバイダは応答時間に応じて最大 4、無いもの(ローカル等)は 1、1ステップ合計で最大 6)、各プロバイダの `rpm` / `tpm` と 429 の停止はこれまでどおり守ります。従来どおり1件ずつにしたい場合は全体設定に `"parallel": 1` を書きます(任意のキー。省略で自動)
- 出力が `max_output_tokens` で切れたチャンクは、別のプロバイダで同じ大きさを試さず、すぐ半分に分けます
- `use_when_wait_over_sec` は互換のため従来どおり読みますが、新しい例(構成案C)では使っていません
- 例の設定(`fedisum.example.json`)を Mistral 2モデル(14b / 8b) + Groq 3モデルの構成に差し替えました(`open-mistral-nemo` は入れていません。open-mistral-nemo は現在 ministral-8b に転送され、枠も共有する(2026-12-06 実測)ため)。プロバイダ名(`name`)は 429 などの停止状態のキーなので、旧例の `mistral-free` から `mistral-14b` のように名前を変えると、その状態は引き継がれません(止まっていない状態から始まるだけで、害はありません)

## reasoning_effort の自動送信と例の設定の見直し(2026-12-06 夜)

DB の変更はありません(スキーマの版は 1 のまま)。設定ファイルもそのまま読めますが、次の挙動が変わります。

- **`base_url` のホストが `api.groq.com` で、モデル名に `gpt-oss` を含むプロバイダには、`reasoning_effort: "low"` を自動で送る**ようになりました。Groq の既定(medium)では推論で出力枠を使い切り、400 `json_validate_failed` で失敗していたためです。ほかのホスト・モデル(Mistral、qwen、ローカルの gpt-oss など)には従来どおり何も送りません。送らない・別の値にしたいときはプロバイダに `"reasoning_effort": "off"` / `"medium"` などを書きます(新しい任意のキー。省略または `"auto"` で自動。README「LLM プロバイダの設定」)。gpt-oss に `"none"` は送れません(400)
- reduce の応答で `notable` の要素がオブジェクトでない(`""` など)ときは、その要素だけ捨てて読むようになりました(以前は応答全体を無効として JSON の再試行に回していた)
- 例の設定(`fedisum.example.json`)を14b → 120b → 8b → qwen → 20b に並べ替えました。120b は reduce 専用(`stages: ["reduce"]`)、8b と qwen は map と reduce の両方(`stages` を外した)、20b は枠が詰まったときの map 補助として最後です。map は 14b → 8b → qwen → 20b、reduce は 14b → 120b → 8b → qwen の順になります。`groq-120b` の `max_output_tokens` は 1500 → 2500(入力枠は `min(5500, 8000 − 2500) = 5500` のまま)。手元の設定を例から作った場合は、必要に応じて同じ変更を写してください(写さなくても動作は従来どおりで、gpt-oss には上の自動送信が効きます)
