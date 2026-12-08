# 利用者向け API 設計 (2026-12-08)

利用者が自分のまとめをスクリプトから取得できる API の設計メモ。
第1段階(取得系)は 2026-12-08 に実装済み。方針と未決事項は同日におきが決定済みで、
§8 に確定事項としてまとめた。

## 0. 方針 (決定)

- **取得系 (読み取りのみ) から始める。** ファーストユーザーは
  てんぷろん自身で、自分のまとめを取得して日記の材料や雑まとめ収集、
  quota 確認に使う想定。
- **認証は個人用アクセストークン。** ログイン中の Web 画面から発行し、
  表示は発行直後の1回だけ、保存はハッシュのみ。スコープは read / write
  の2段で、第1段階は read のみ発行する。失効 UI と最終使用時刻表示を
  持つ。
- **主体はアカウント1系統。** passive (簡易モード) は廃止済み
  (main `3bdf17a`) なので、トークン → アカウント → そのアカウントの
  まとめ、という一本道で設計できる。
- **応答形は既存の exportDoc を土台にする** (`internal/web/export.go`、
  `GET /s/{pid}?dl=json`、`ExportVersion = 1`)。所有者確認は既存の
  `owns()` (アカウント一致の等値比較) を通し、存在しない ID と他人の
  ID は同じ 404 にする。
- **出さないもの:** 登録解除、セッション管理、アカウント切り替えは
  Web 専用のまま API に出さない。
- **CORS は開けない。** ブラウザからの直接利用は想定しない。
  認証は `Authorization: Bearer` のみで、cookie 認証と混ぜない
  (cookie が付いていても API では無視する)。クエリ文字列での
  トークン受け渡しも受け付けない。

現行の土台 (実物確認済み):

- Web ルートは全て HTML 中心で、内部 JSON エンドポイントは無い。
  JSON が出るのはまとめページの `?dl=json` ダウンロードだけ。
- `exportDoc` は version / account / since / until / made / expires /
  headline / topics / notable / mentions / fetched / summarized /
  feed_from を持つ。ページに見えるものだけを書き出す形で、雑まとめは
  ダウンロードには含まれない (Result の Zatsu はページの脇カード専用)。
- quota は `store.QuotaUsage(ownerKey, limit)` で読める
  (直近24時間の counted run 数と、次に受け付ける時刻)。
  既定 `runs_per_day` は3。daily は数えないが、daily both の追加1枠とその予約、手動 both の2枠は数える。
- 一覧の材料は `store.RecentResults` (done で結果が残っている run を
  新しい順に)。トップページは上限30件で使っている。
- access log はメソッド・ルート・短縮したパス・状態・バイト数・時間・
  IP だけを記録し、クエリ文字列もヘッダも記録しない
  (`internal/web/accesslog.go`)。
- freeze (メンテナンス) 中は POST 等の書き込みが 503 になり、
  ページの読み取りはできる (`internal/web/web.go` の `frozen`)。

## 1. エンドポイント

### 第1段階 (読み取りのみ、read スコープ)

| メソッドとパス | 内容 |
|---|---|
| `GET /api/v1/me` | 自分のアカウントと quota 残り、進行中 run の有無 |
| `GET /api/v1/summaries` | 自分のまとめ一覧 (新しい順、ページング付き) |
| `GET /api/v1/summaries/{pid}` | まとめ本文 (exportDoc 互換 + 追加項目) |

`{pid}` はまとめページと同じ public_id。run の内部 ID は出さない。

### 将来 (第1段階では実装しない)

- 第2段階 (write スコープ): `POST /api/v1/runs` (期間指定つき開始。
  進行中なら既存 run を返す冪等な形)、`GET /api/v1/runs/{id}/status`
  (状態確認)。quota 超過は 429 + 次回受付時刻
  (`store.LimitError.NextMs`)。cron や bot 連携から定期実行を回す用途。
- 第3段階 (write スコープ): daily 時刻・雑まとめ設定の読み書き、
  まとめ削除。破壊的操作はスコープで分ける。

第2・3段階のパスや形は、その段階で改めて設計する。ここでは
「read で始めて、write は後から足す」ことだけを固定する。

## 2. 応答 JSON の形

共通:

- `Content-Type: application/json; charset=utf-8`、
  `Cache-Control: private, no-store`、`X-Robots-Tag: noindex, nofollow`
  (まとめページと同じ扱い)。
- 時刻は exportDoc と同じ RFC3339 文字列 (サーバーのローカル時刻の
  オフセット付き)。

### GET /api/v1/me

```json
{
  "account": "@user@host",
  "host": "host",
  "username": "user",
  "api": "misskey",
  "daily_hour": 7,
  "daily_target": "htl",
  "quota": { "limit": 3, "used": 1, "left": 2, "next_at": null },
  "active_run": null,
  "result_days": 7,
  "token": { "name": "diary", "scopes": ["read"], "expires": "2027-12-08T00:00:00+09:00" }
}
```

- `daily_hour` は未設定なら null。`daily_target` は毎日のまとめの対象 (`htl` / `ltl` / `both`)。`api` は accounts.api
  ("misskey" / "mastodon")。
- `quota.next_at` は上限に達しているときだけ次回受付時刻、
  それ以外は null (`QuotaUsage` の nextMs が 0 のとき)。
  `limit` が 0 以下 (無制限) の構成では used だけ数えて left は
  null にする、という形を提案する。
- `active_run` は進行中 run があれば
  `{ "state": "mapping", "since": ..., "until": ... }` 程度の最小形。
  状態文字列は store の state をそのまま出す。
- `token` は今使っているトークンの名前・スコープ・期限。
  スクリプト側の自己確認用。

### GET /api/v1/summaries

```json
{
  "summaries": [
    {
      "id": "public_id",
      "headline": "…",
      "since": "…", "until": "…", "made": "…", "expires": "…",
      "daily": true,
      "fetched": 812, "summarized": 640,
      "url": "/s/public_id"
    }
  ],
  "next_cursor": "…"
}
```

- 対象は自分の done で結果が残っているまとめだけ
  (`RecentResults` と同じ条件)。進行中・失敗・期限切れは含めない。
- 並びは新しい順 (created_ms 降順)。
- ページングはカーソル方式を提案する: `?limit=20&cursor=…`。
  limit 既定20、上限50。カーソルは (created_ms, id) を符号化した
  不透明な文字列で、次が無ければ `next_cursor` は null。
  保持期間 (既定7日) と1日の回数から件数は多くならないが、
  後から上限が変わっても壊れない形にしておく。
- `daily` は period_kind が daily かどうか。`fetched` / `summarized`
  は結果の stats から。headline は結果 JSON から取る
  (トップページの一覧と同じ作り)。

### GET /api/v1/summaries/{pid}

exportDoc そのものに、次の項目を足した形を提案する。

- `id`: public_id (一覧との突き合わせ用)。
- `zatsu` / `zatsu_shorts`: 雑まとめ。ダウンロードには含まれないが、
  ファーストユーザーの用途 (雑まとめ収集) のため API では出す。
  ただしページ表示と同じく、本人の雑まとめ設定が ON のときだけ
  含める (設定 OFF の人のまとめから機械的に文片を渡さない)。
  素材不足で生成されていない場合は項目ごと省略する。

`version` は exportDoc の `ExportVersion = 1` のまま使う。
項目の追加は任意項目として行い、互換を壊す変更のときだけ版を上げる。
API 自体の版はパスの `/api/v1` で表す (後述)。

期限切れ・未完成の扱い:

- 自分のまとめで保持期限を過ぎたもの: **410** (`summary_expired`)。
  まとめページが期限切れを本人にだけ 410 で示すのと同じ線。
- 自分の run でまだ結果が無いもの (進行中): **409**
  (`summary_not_ready`)、応答に現在の state を含める。
- 存在しない ID、他人の ID: どちらも **404** (`not_found`) で
  区別しない。期限や状態も漏らさない。

## 3. トークン

### 発行・失効 UI (提案)

- ログイン中の画面に「API トークン」ページ (`GET /tokens`) を置き、
  トップページの「ログイン中の端末」の並びからリンクする。
  セッション管理 (`/sessions`) とは別ページにする
  (端末トークンは利用者のサーバー側の権限で、こちらは fedisum 自身の
  API 権限。混ぜると説明が難しくなる)。
- 発行は名前 (用途メモ) を必須にして `POST /tokens`。
  CSRF は既存の csrf トークン + Origin チェックを通す。
  発行直後の画面でだけトークン全文を1回表示し、その画面も
  `Cache-Control: private, no-store`。再表示はできない。
- 一覧には名前・スコープ・作成日時・最終使用時刻・期限・
  トークンの先頭数文字だけを表示する。失効は `POST /tokens/revoke`
  (CSRF 必須) で即時有効。
- freeze 中は発行・失効とも POST なので既存の仕組みで 503 になる。

### トークンの形と保存 (提案)

- 形は `fds_` + 32バイトの乱数を base64url で符号化した文字列。
  接頭辞はログや設定ファイルに紛れたときに見つけやすくするため。
- 保存は SHA-256 ハッシュ (hex) のみ。乱数が十分に長いので、
  パスワードのような遅いハッシュは要らない。照合はハッシュの
  等値検索で行う。
- 表示用の先頭数文字 (`fds_ab12…` 程度) だけ別に保存する。

### 有効期限と本数上限 (決定)

- 期限は発行時に選べる形にする: 30日 / 90日 / 365日 / 無期限、
  既定は365日。スクリプト用途では無期限が楽だが、漏れたときに
  気付く機会が無くなるので、既定は期限つきに寄せる。
- 本数上限はアカウントあたり有効なトークン10本とする。
  用途ごとに分けて失効できる余地を残しつつ、無制限にはしない。
- スコープは read / write の2段。第1段階は read のみ発行でき、
  write は第2段階で発行可能にする。write は read を含む
  (write トークンは読み取りもできる)。

### テーブル設計 (スキーマ版4前提)

現行スキーマは版3 (passive 廃止)。API トークンは次の版4で足す。

```sql
CREATE TABLE IF NOT EXISTS api_tokens (
  id VARCHAR(32) PRIMARY KEY,
  account_id VARCHAR(32) NOT NULL,
  name VARCHAR(64) NOT NULL,
  token_hash VARCHAR(64) NOT NULL,
  token_prefix VARCHAR(16) NOT NULL,
  scopes VARCHAR(64) NOT NULL,        -- "read" / "read write"
  created_ms BIGINT NOT NULL,
  expires_ms BIGINT,                  -- NULL = 無期限
  last_used_ms BIGINT,
  revoked_ms BIGINT                   -- NULL = 有効
);
-- 索引: token_hash の一意索引、アカウント別一覧用の (account_id, created_ms)
```

- **版番号は API が先に取る (決定):** グループ機能の設計メモ
  (`tenpu/group-design`) もスキーマ版4を狙っていたが、API が版4、
  グループ機能は版5にずらす。同じ版番号は同じスキーマ、という
  PHP 版との共有の約束があるので、PHP 側にも同じ番号で入れる
  必要がある。
- 新規 DB 向けの `schemaTmpl` にも表を足し、版4の step は
  「無ければ作る」冪等な形にする (既存 step の作法)。
- export/import の表一覧に `api_tokens` を含める (次節)。admin の
  status 表一覧にも件数表示のため足す。
- 登録解除 (`DeleteAccount`) でそのアカウントのトークンも消えるよう、
  削除経路に足す。失効済み・期限切れ行の掃除は retention に
  小さく足す (例: 失効・期限から30日で削除)。

### 最終使用時刻の更新

- 認証成功のたびに書くと読み取り API が毎回書き込みになるので、
  前回更新から1分以上たったときだけ更新する形を提案する。
- freeze 中は書き込みをしない約束なので、最終使用時刻の更新も
  止める (読み取り自体は通す)。

### export/import でトークンを残す (決定)

引越し (サーバー移行や DB export/import) でトークンが消えると、
利用者のスクリプトが全部止まって迷惑をかける。そのため
`api_tokens` は export に含め、移行先でも同じトークンがそのまま
使える形にする。

- 含めるのはハッシュとメタデータ (名前・スコープ・期限・
  最終使用時刻・失効時刻・先頭数文字) だけ。平文トークンは
  サーバーに保存していないので、含めようがない。import 先でも
  照合はハッシュの等値検索でそのまま成立する。
- その代わり、export ファイルは「認証情報のハッシュを含む
  ファイル」になる。ハッシュ自体はトークンとして使えないが、
  ファイルが漏れれば移行先の DB に取り込んで使える形になるため、
  export 実行時の案内と UPGRADING に「export ファイルは秘密として
  保管する」旨を明記する。export は運営者だけが実行できる
  前提を変えない。
- import 時は、api_tokens を取り込むかどうかを選べる形にする
  (既定は取り込む。引越しで残すのが目的のため)。取り込まない
  選択は、漏れた export ファイルから復旧する場合などに使う。
  取り込み時はアカウントとの対応が保たれること (account_id の
  付け替えが import の既存の仕組みに乗ること) を実装時に確認する。
- export 版は、api_tokens を含む形で版を上げる (現行の DB export
  版2の次、版3)。旧版 export の読み込みは既存の作法どおり
  (読める範囲で読むか、明示的に拒否するかは現行の版の扱いに
  合わせる)。PHP 版と export 形式を共有しているので、版の
  上げ方は PHP 側と歩調を合わせる。
- 失効済み・期限切れの行もそのまま含める (移行先で失効状態が
  戻らないようにするため)。掃除は retention の既存の周期に任せる。

## 4. rate limit・freeze・エラー・バージョニング

### rate limit (決定)

- トークンごと (あわせてアカウントごと) に分単位の上限を置く。
  読み取り系は緩く、**60回/分** とする。日記材料の取得や
  quota 確認には十分で、誤ってループしたスクリプトの歯止めになる。
- 実装はプロセス内メモリのトークンバケットでよい。API を受けるのは
  serve プロセスだけなので、複数プロセス間の共有は要らない
  (再起動でリセットされるのは許容する)。
- 超過は **429** (`rate_limited`) + `Retry-After` ヘッダ。
- 認証失敗 (不正トークン) は IP ごとにも緩い上限を置く
  (例: 20回/分)。トークンの乱数が長く総当たりは現実的でないが、
  ログと負荷の歯止めとして。

### freeze 中の扱い

- 第1段階の GET は freeze 中も通す (ページの読み取りと同じ)。
  最終使用時刻の更新だけ止める (前節)。
- 将来の書き込み系 (POST) は freeze 中に **503** (`maintenance`) を
  JSON で返し、`Retry-After: 600` を付ける
  (HTML の maintenance ページと同じ値)。既存の `frozen`
  ミドルウェアは HTML を返すので、API パスでは JSON 版に
  差し替える必要がある。

### JSON エラー形式

```json
{ "error": { "code": "not_found", "message": "まとめが見つかりません" } }
```

- `code` は機械可読の安定した文字列、`message` は利用者向けの短い文。
  内部エラーやプロバイダのエラー文は含めない。
- 主な対応: 400 `invalid_request` (limit・cursor の不正)、
  401 `unauthorized` (トークン無し・不正・失効・期限切れ。
  `WWW-Authenticate: Bearer` を付ける。失効と期限切れと不正は
  区別しない)、403 `forbidden` (スコープ不足)、
  404 `not_found`、409 `summary_not_ready`、410 `summary_expired`、
  429 `rate_limited`、503 `maintenance`、500 `internal`。
- 未知の `/api/v1/...` パスとメソッド違いも JSON で返す
  (404 / 405)。HTML のエラーページに落とさない。

### バージョニング

- パスに版を入れる: `/api/v1/...`。互換を壊す変更は `/api/v2` を
  新設し、v1 はしばらく併存させる。任意項目の追加は版を上げない。
- 応答の `version` (exportDoc の版) とは別物として扱う。

### CSRF との切り分け

- 既存の `secure` ミドルウェアは全 POST に Origin / Sec-Fetch-Site
  チェックをかける。API は Bearer 認証で cookie を使わないため
  CSRF の対象にならず、将来の POST API では `/api/` 配下を
  このチェックから外す必要がある。その代わり CORS ヘッダは一切
  付けず、`OPTIONS` には 405 を返す。

## 5. セキュリティ上の注意

- **漏洩時の影響範囲 (read):** 自分のまとめ本文 (話題・注目ノート・
  メンションの抜粋と URL)、一覧、quota 状況が読める。それ以上は
  できない: run 開始・削除・設定変更・登録解除は不可で、
  利用者のサーバー側トークン (account_tokens) にも触れない。
  write を出す第2段階以降は quota 消費と設定変更まで広がるので、
  スコープを分けて発行できる形を維持する。
- **存在の有無を漏らさない:** 他人のまとめ ID と存在しない ID は
  同じ 404。期限切れ (410) と未完成 (409) は所有者確認を通った
  場合だけ返す。トークンの失効・期限切れ・不正も同じ 401。
- **access log にトークンを残さない:** 現行の access log は
  ヘッダとクエリ文字列を記録しないので、`Authorization` は残らない。
  パスの public_id は既存の仕組みで4文字に短縮される。
  アプリケーションログにもトークン全文・ハッシュを書かない
  (トークン ID とアカウント ID まで)。
- **トークンを URL に入れさせない:** クエリでの受け渡しを受け付けず、
  ドキュメントにも書かない。URL はログや履歴に残るため。
- **発行画面の扱い:** トークン全文の表示は1回だけ、その画面は
  no-store。発行・失効はログイン必須 + CSRF 必須で、
  API トークン自体では発行・失効できない (自己増殖を防ぐ)。
- **保存はハッシュのみ:** DB が漏れてもトークンとしては使えない。
  表示用の先頭数文字だけが平文で残る。

## 6. ドキュメントの置き場所 (決定)

- 第1段階は、about ページに短い節「API」を足して
  (何ができるか、トークン発行ページへのリンク、ブラウザからは
  使えない旨)、詳細はリポジトリの文書に置く。
  ファーストユーザーが内部利用なので、まず形を固める方が先。
- 利用者が増えたら、詳細を別ページ (`/api-docs` のような HTML) に
  出す。about 本体にエンドポイント表まで入れると、整理したばかりの
  about がまた壁になるので、about には入口だけ置く。

## 7. 実装時の確認項目 (メモ)

- ルート追加は `internal/web/web.go` の mux に `/api/v1/...` を足し、
  認証ミドルウェア (Bearer → api_tokens 照合 → アカウント解決 →
  スコープ確認) を API 配下だけにかける。
- まとめ本文は summary ハンドラの認可・期限確認・view 構築を
  共通化して使う (ダウンロードと同じ経路)。雑まとめは
  `fillZatsu` の設定確認を流用する。
- テスト: 認証なし・不正・失効・期限切れが同じ 401 になること、
  他人の ID と存在しない ID が同じ 404 になること、期限切れが
  本人にだけ 410 になること、雑まとめ設定 OFF では項目が出ないこと、
  rate limit の 429、freeze 中に GET が通り最終使用時刻が
  更新されないこと、access log にトークンが残らないこと。

## 8. 確定事項と残る未決 (2026-12-08 おき決定)

確定:

- トークンの有効期限は発行時に 30日 / 90日 / 365日 / 無期限から
  選び、既定は365日。本数上限はアカウントあたり有効なもの10本。
- スコープは read / write の2段で、write は read を含む。
  第1段階は read のみ発行する。
- 一覧に進行中・失敗の run は含めない。進行中は `/me` の
  active_run で示す。
- 雑まとめは本人の雑まとめ設定が ON のときだけ応答に含める。
- rate limit は読み取り60回/分 (トークン・アカウント単位)、
  認証失敗は IP ごと20回/分。
- ドキュメントは about に短い入口の節を置き、詳細はリポジトリ
  文書に置く。利用者が増えたら `/api-docs` 別ページを検討する。
- スキーマ版4は API が先に取る。グループ機能は版5。
- export/import に api_tokens を含める (ハッシュとメタデータのみ、
  平文は保存していないので含められない)。引越しでトークンが
  消えて利用者のスクリプトが止まるのを避けるため。export 版を
  上げ、import 時に取り込むか選べる形にし、export ファイルは
  秘密として保管する旨を案内する (§3 の export 節)。

実装時の決定 (2026-12-08):

- about の API 節は、できること・発行ページへのリンク・
  ブラウザからは使えない旨・エンドポイント3件の一覧を置いた。
- import 時の取り込み選択は `fedisum import -skip-api-tokens`
  (既定は取り込む)。account_id は export のまま運ばれるので
  付け替えは不要で、往復テストで確認した。
