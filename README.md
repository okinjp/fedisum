# fedisum

Misskey / Mastodon 系のホームタイムラインを「前回見たとき以降」で、ローカルタイムラインとホーム＋ローカル合体を直近24時間でまとめるセルフホスト型サービス。MIT ライセンス。

- 要約するのは既定で **公開・ホームのノート**(`include_home: false` で公開のみ)。フォロワー限定・ダイレクトは件数のみ(ローカル LLM のときだけ followers を含める設定あり)
  - **`local: true` は運営者の自己申告**です。fedisum はそのプロバイダが本当にこのホストで完結しているかを確かめられません。`local: true` のプロバイダの `base_url` がループバック・プライベート・リンクローカルのアドレスでない場合(名前は解決して判定)、`serve` / `work` の起動時に警告ログを出します
  - まとめのページは、秘密 URL を知っていても持ち主本人のログインが必要です
- 返信で連なる投稿(自己リプライの連投も、複数人の会話も)は、先頭のノートにまとめて1件の会話として要約します。CW・bot・#nobot などで除外されたノートがあればそこで切れます。LLM には「@著者: 本文」を ` / ` でつないだ1行で渡し(1人だけの連投は本文だけ)、返信が7件を超えると最初と最新を残して間を省きます。まとめページには「会話 N件」と出します
- 要約の言語は本人の Misskey の言語設定(日本語以外は英語)
- bot と、プロフィールに `#nobot` がある人のノートは除外
- LLM は OpenAI 互換 API を複数つなぎ、上から順にフォールバック(ローカル → 無料枠)。RPM / TPM で送信間隔をあけ、429 はプロバイダごとに読み解いて(Gemini の日次枠、Mistral の上限 0、Retry-After など)止める時刻を DB に記録する。再起動や cron の `work` をまたいでも止めた時刻は保たれる(詳しくは「LLM プロバイダの設定」)
- 要約文の Markdown は整形する: DM では `**太字**` だけ残し、メンション・ハッシュタグ・MFM 関数などは全角にして無害化(LLM が書いた `@user` で DM の宛先が増えないように)
- 単一の静的バイナリ(CGO なし)。DB は SQLite。SQL は SQLite / MySQL / PostgreSQL 共通の範囲で書き、upsert など違う部分だけ方言別に生成(Go 版が同梱するドライバは SQLite のみ。MySQL / PostgreSQL は組み込み利用時に `store.OpenDB` でドライバを渡す形で使える。バイナリの設定で接続する形は未対応)

## 使い方

```sh
CGO_ENABLED=0 go build -trimpath -o fedisum ./cmd/fedisum
export FEDISUM_SECRET=$(./fedisum genkey)   # トークン暗号化とクッキー署名の鍵。なくすと全員再ログイン(交換は「鍵のローテーション」)
cp fedisum.example.json fedisum.json       # base_url と providers を編集
./fedisum check                            # 設定を検証(下記)
./fedisum migrate
./fedisum serve                            # Web + ワーカー
```

リバースプロキシ(Caddy / nginx)で HTTPS を終端し、`base_url` をその URL にする。

更新するときは、先にバックアップを取ってから `./fedisum migrate -dry-run` で内容を確かめてください。手順・ダウングレード非対応・版ごとの変更点は [UPGRADING.md](UPGRADING.md) にあります。

cron だけで動かす場合は `serve` の代わりに Web を別に立て、`fedisum work -for 50s` を毎分実行してもよい。`serve` と cron の `work` を同時に動かしても、同じ run のステップやメンションを二重に処理しません(run はリース、メンションは処理中の記録で排他。DM は1回だけ送る)。

定時実行(決まった時刻に自動でまとめる)は v1 にはありません。

### 設定の検証(`fedisum check`)

`./fedisum check -config fedisum.json` は、DB を開かずネットワークにも出ずに設定を検証し、既定値を補った実効設定(providers の並びと実効の入力上限、チャンクの大きさの決まり方、保持期間、bot の有効無効、必要な環境変数が設定されているか)を表示します。環境変数の値は表示しません。

- 未知のキー(タイプミス)はエラーです。設定の読み込み自体は未知キーを無視するので、書いたつもりの設定が効いていないことに気づけます。廃止済みの旧キー(`retention.keep_raw_days`、providers の `rpd` / `tpd`)は「無視される」警告になります
- 効かない設定は警告です(例: `include_followers: true` なのに `local` な provider が無い、`tpm` が `max_output_tokens` 以下、`base_url` が公開ホストで http、`allowed_hosts` が空で全サーバー許可、ホスト型 provider に `rpm` / `tpm` が無い)
- 環境変数が未設定なのは警告です(配備前に設定だけ確かめる使い方のため)。設定されているが形式が違う `FEDISUM_SECRET` はエラーです
- 終了コードはエラーで 1、警告だけなら 0。`-strict` を付けると警告でも 1 になります(CI 向け)

### Docker

```sh
docker build -t fedisum --build-arg VERSION=$(git describe --always) .
docker run --rm fedisum genkey                       # FEDISUM_SECRET を作る
cp compose.example.yaml compose.yaml                 # fedisum.json と fedisum.env は ./config/ に
docker compose up -d --build
docker compose kill -s HUP fedisum                   # 設定の再読み込み(SIGHUP)
```

- イメージは scratch に静的バイナリ・CA 証明書・タイムゾーンだけ。非 root(UID 65532)で動き、データは `/data`。
- **コンテナでは `fedisum.json` を必ず `"listen": "0.0.0.0:8080"` にする。** `127.0.0.1:8080` のままだとコンテナ自身のループバックでしか待ち受けず、ホストからの転送が届かない(`curl: (56) Recv failure: Connection reset by peer`)。外への公開は compose の `ports: "127.0.0.1:8080:8080"` で絞り、HTTPS はリバースプロキシで終端する。
- `"db"` は `"/data/fedisum.db"` にする(`/data` 以外は読み取り専用)。
- ページの時刻はプロセスのタイムゾーンで出るので `TZ=Asia/Tokyo` などを渡す。
- `./config` をディレクトリごと `/etc/fedisum` にマウントする(ファイル単位だと、vim などで保存したとき古い中身を見続ける)。`fedisum.json` の変更は SIGHUP(対象キーのみ)か `docker compose restart`、`fedisum.env` の変更は `docker compose up -d --force-recreate` で反映。
- `serve` は起動時に migrate するので、別に `migrate` を流す必要はない。
- `/data` をホストのディレクトリにバインドするときは、UID 65532 に書き込み権限を与える(`chown 65532:65532 dir`)。
- 複数アーキテクチャ: `docker buildx build --platform linux/amd64,linux/arm64 .`(ビルドはホストのアーキテクチャで行い、Go のクロスコンパイルを使うのでエミュレーション不要)。

うまくいかないとき:

| 症状 | 原因と対処 |
|---|---|
| `Connection reset by peer`、ログは `listening addr=127.0.0.1:8080` | `listen` を `0.0.0.0:8080` にして `docker compose restart` |
| `invalid character ... looking for beginning of value` | `fedisum.json` の構文エラー。`]` や `}` の直前の余分なカンマが多い |
| `error: providers[1].rpmm: unknown key`(`fedisum check`) | 設定キーのタイプミス。読み込みでは無視されるので、直すまでその設定は効いていない |
| `config: env XXX is empty` | `bot.token_env` や `api_key_env` に書いた名前の環境変数が `fedisum.env` にない(名前の書き間違いを含む) |
| ログインで `bad origin: request from ..., base_url is ...` | ブラウザで開いている URL と `base_url` が違う(CSRF 対策で POST を拒否)。リバースプロキシ経由なら公開 URL を `base_url` に、手元の試験なら `http://127.0.0.1:8080` にして restart。MiAuth の戻り先も `base_url` |
| 設定を直したのに反映されない | `fedisum.json` は `docker compose restart`(対象キーは SIGHUP でも可)。`fedisum.env` は `docker compose up -d --force-recreate` が必要 |
| ログの `version=dev` | `--build-arg VERSION=...` を渡していないだけで、動作に影響はない |

## まとめの作り方

MiAuth(Misskey)/ OAuth(Mastodon 系)で登録した人の、本人の `notes/timeline`(HTL)と `notes/mentions` を本人のトークン(読み取りのみ)で読みます。未登録の人には bot が登録リンクを返します。

## 処理の流れ

- `queued → fetching(timeline を100件ずつ遡る) → mentions → screening(users/show で #nobot 確認) → chunking → mapping(チャンクごとに LLM) → reducing → delivering(bot からのダイレクト投稿) → done`

各ステップは短く冪等で、状態は DB にある。LLM の予算切れや 429 は失敗に数えず、再開時刻まで待つ。期間は [開始, 終了) の半開区間。

- 1人に未完了の run は1本だけ(Web と Bot から同時に頼んでも1本)
- 対象はホーム / ローカル / ホーム＋ローカル(合体)から選べる。合体は両方を取得して重なったノートを正規URI(同一サーバーではノートID)で1件にし、1つの要約にする。取得は対象ごとに `max_notes` 件まで、要約に回す総量は会話単位で `max_notes` × 対象数まで(各対象に最低保証 `min(1000, max_notes)` 件、残りは共有)。溢れたときは期間全体から時間バケット(1時間1つ、下限6・上限48)で均して抽出し、そのことをまとめページに書く。配分の優先順位は、(1) 各対象の最低保証分(対象ごとに時間バケットで間引く)、(2) 残りの共有分(全体で間引く)の順で、`max_notes` を下げた設定では保証も `min(1000, max_notes)` に縮む。保証は取得できた範囲での下限で、取得上限(`max_notes` 生件数)まで読んでも返信の連鎖を会話に畳むことや除外で会話単位が保証に届かないことがある(その場合はまとめページに理由と件数を書く。深く取り直すことはしない)。片方の取得に失敗したらもう片方だけの部分成功として届け、両方失敗したときだけ run を失敗にする。メンションは対象によらず別枠表示
- 1日の上限(`runs_per_day`)は暦日ではなく直近24時間の移動窓で数える(使った枠は、使った時刻から24時間後に窓を抜けて戻る)。毎日のまとめの予約(下記)はこの窓とは別に、設定から解除まで常時1枠を占有し続ける常駐の確保で、暦日で切り替わらない。予約行は `run_quota` の一意な行として原子的に確保・解放する。手動のホーム＋ローカルは2回分を先に確保し、残り1回では開始できない。失敗した run は数えない(部分成功は数える)。登録解除しても数は戻らない。上限に達すると、次に使える時刻を返信・画面に出す
- まとめの DM は1回だけ送る。送信結果が分からない失敗(タイムアウト・502/503/504)では再送しない(ページは見られる)
- 本人のトークンが拒否されたら「再登録が必要です」と登録リンクを DM。LLM のキーが拒否されて止まっている間は、利用者に1回だけ「遅れています」と DM
- LLM のエラー本文はログ・画面に出さない(ステータスと分類だけ)

## ログイン(spec/v1.md §1a)

ログイン欄には `@user@host` を入れます(ホスト名だけ、`https://host/@user` のようなプロフィール URL でも可。`http://` は受け付けません)。入力からサーバーを読み取り、そのサーバーに機能 probe を送ってログイン方式を決めます(判定は同じ作者の [fediprobe](https://github.com/okinjp/fediprobe) が行います)。

- Misskey 系 → MiAuth
- Mastodon API を話すサーバー(Mastodon・Fedibird・kmyblue・Pleroma/Akkoma・GoToSocial など)→ OAuth 2.0 の認可コードフロー。サーバーが S256 の PKCE を示していれば使う。アプリ登録(`POST /api/v1/apps`)は最初のログイン時に1回だけ行い、`oauth_apps` に保存(`base_url` やスコープが変わったら登録し直す)
- 判別できないとき(書式が読めない、`http://`、接続できない、混雑で判定が途中で止まった)は「入力内容からあなたのサーバーを判別できませんでした」、判別できたが方式が無いとき(Misskey の MiAuth なし、Lemmy など)は「あなたのサーバーは、対応していません」。`allowed_hosts` に無いサーバーも後者
- ログイン欄の初期値は、そのブラウザで前回ログインしたホスト(クッキー `fedisum_host`、400日)
- `POST /login` はクライアント IP ごとに 1 分 20 回まで(超えると 429 と `Retry-After`、フォームに「ただいまログインが混み合っています」)。IP は `web.client_ip_header` に従う(アクセスログと同じ)。制限の記録はメモリ上に最大 1 万件で、10 分使われないものから捨てる
- 未完了のログイン(MiAuth のセッション・OAuth の認可)は種類ごとに 5000 件まで。新しく作る前に期限切れ(15 分・10 分)を消し、それでも上限なら 503 と同じ案内を返す
- 送信できるフォームの本文は 64 KiB まで(超えると 413)。`multipart/form-data` は受け付けない(415)

### 端末ごとのトークンとセッション管理

- ログインのたびに、その端末(署名付きクッキー `fedisum_dev`、400日)専用のトークンを持ちます(1アカウント最大5台。超えると最も長く使っていない端末を終了)
- 同じ端末で再ログインすると、その端末の古いトークンを 10 分後にサーバー側で取り消して入れ替えます(実行中の処理が古いトークンで終わるのを待つため)
- 新しい端末からのログインは、bot からダイレクト投稿で知らせます(最初の登録と同じ端末での再ログインでは送らない)
- `/sessions`(トップの「ログイン中の端末」)で端末の一覧(端末の目安・最終利用・ログイン日時)と「この端末を終了」。終了とログアウトはその端末のセッションを消し、トークンを取り消します。ただしアカウントの最後の1つは毎日のまとめのために残し、「ログアウト済み」と表示します
- まとめの実行は、最後に成功したトークンを使います。401 で拒否されたトークンだけを外して別の端末のトークンで続け、有効なトークンが無くなったときに一度だけ bot から「連携が切れたため、まとめを止めて登録データを削除しました」と知らせて登録を削除します
- 取り消し(revoke)は `serve` / `work` のループが 30 秒ごとに行います(Misskey は `POST /api/i/revoke-token`、Mastodon 系は `POST /oauth/revoke`)。取り消しに対応していないサーバー(4xx)はそこで諦め、通信エラー・5xx は 1 日まで再試行します
- 登録解除では、そのアカウントの全トークンをすぐ取り消します
- 旧版への切り戻しに備え、`accounts.token_enc` には最後に成功したトークンを書き続けます

## 権限

求める権限は読み取りだけです。利用者への通知には bot の設定が必要です。

Mastodon 系の OAuth で求めるスコープは `read:accounts read:statuses read:notifications read:filters`(サーバーが scope 一覧を出していて、その中にこれらが無く `read` があるときは `read`)。書き込みのスコープは求めません。

MiAuth で求める権限は `read:account` だけです(HTL の取得用)。グループへの紐付け・再認可の認可でのみ `read:mutes` を追加します(Mastodon 系も同じく、その導線でのみ `read:mutes` を追加。サーバーが粗い `read` しか出さない場合は `read` のまま)。

まとめは bot アカウントから本人だけに見えるダイレクト投稿(`specified`)で届く。

bot トークンの権限は `read:account`, `write:notes`。他サーバーのユーザーにも、bot のサーバーが `users/show`(username + host)で解決したうえで送る。

## グループ(複数アカウントの合体)

自分の複数アカウントを紐付けると、アカウントごとに選んだタイムライン(ホーム / ローカル / ホーム＋ローカル。グループ画面で主アカウントが選びます。既定はホーム)を合わせた「グループ」のまとめを作れます。トップの「グループ」カードからグループ画面(`/group`)へ進み、ログイン中に別の自分のアカウントを認可すると紐付けられます(所有証明)。最初に紐付けたアカウントが主アカウントです。1アカウントは1グループまでで、人数の上限は `group_max_members`(既定20、負で無制限。超えた既存グループはそのまま使え、新規参加だけ止まります)。

- グループのまとめは対象タイムライン数分の回数を主アカウントの上限で使います(ホーム＋ローカルのアカウントは2回分)。取得はタイムラインごとに `max_notes` 件まで、要約の総量は会話単位で `max_notes` × 対象タイムライン数まで、各タイムラインに最低保証 `min(1000, max_notes)` 件(配分の規則は「処理の流れ」)。同じ投稿は正規URIで1件にまとめ(URI の無い投稿は同じサーバー内ではノートIDで1件にまとめ)、帰属はアカウントと対象別の件数で出します
- 取得はタイムラインを順に読むため、所要時間と要約量は対象タイムライン数に比例します(グループ画面と対象選択に見積もりを出します)
- 片方のアカウントの取得に失敗したら残りだけの部分成功として届け、回数は返却しません(まとめページに明示)。全アカウント失敗したときだけ run を失敗にして返却します
- ミュートは和集合です。どのアカウントでミュートした人も、全アカウント分から除きます。そのため紐付け(と再認可)の認可でのみミュート一覧の読み取り権限(`read:mutes`)を追加で求め、通常のログインでは求めません。一覧はまとめ1回につきメンバーごとに1回だけ取得し(ページの間に短い待ちを入れます)、そのまとめの間だけプロセスのメモリに置いて使い回し、DB には保存しません。ワードミュートは対象外です(Mastodon 系のフィルターは取得結果に付く分が効きます)。権限が未再認可のアカウントが混ざると、その分のミュートは和集合に入らず、グループ画面とまとめページに明示します(止めずに警告して続行)
- ミュート一覧の取得に失敗したとき(429・サーバーエラー・通信エラー)は、同じプロセスに直近 24 時間以内に最後まで読めたそのアカウントの一覧があればそれを使い、まとめページに「前回読めた一覧を適用している」と出します。なければ、そのメンバーのミュートが他のアカウント分に反映されていない可能性があることをまとめページに出して、止めずに警告して続行します。権限を拒否された(再認可が必要な)場合も同じで、前回の一覧がなければ未再認可と同じく警告して続行します。一覧が長すぎて最後まで読めなかったときは、読めた分(と前回の一覧)を使い、その旨を出します
- メンションは別枠でアカウント別に出します。上限は合計 `100 + 50×(メンバー数−1)` 件です
- 「前回以降」の起点はグループ専用に持ち、メンバーの個別の起点は動かしません
- まとめはメンバー全員が見られます(削除は主アカウントだけ)。お知らせの DM は主アカウントへ送ります。雑まとめの設定はグループ(主アカウントが変更)、未設定なら主アカウントの設定を使います
- グループの毎日のまとめはグループ画面で主アカウントが設定します。毎日その時間帯にメンバーごとの対象の直近24時間をまとめ、設定時から手動(対象タイムライン数−1)回分を確保し、実行時に使用します(設定から解除まで常時占有)。設定解除すると手動回分がもどります。確保できないときは設定を受け付けません。失敗した分は返却し、その日は再予約しません。メンバー個別の毎日のまとめは参加中は発火せず(画面に明示)、設定は残って離脱すると戻ります。メンバー数や対象が変わると予約の重みは自動で調整します(対象を増やす変更は、増える分を確保できないときは受け付けません)
- サーバー全体で止める設定 `group_enabled`(既定 `true`)があります。`false` にするとグループ画面・対象・紐付け・即切り替えを出さず受け付けず、グループの毎日のまとめは発火せず予約も解放され、メンバー個別の毎日のまとめが戻ります。既存のグループとそのまとめはメンバーが閲覧できるまま残るので、`true` に戻すと元どおり使えます。変更は再起動で反映します
- 離脱してもアカウントと個別のまとめは残ります。グループのまとめはグループに残り、離脱後は見られません。主アカウントが離脱・登録解除すると最も長くいるメンバーが引き継ぎ、最後の1人が離れるとグループは解散してグループのまとめも削除されます
- 登録を解除した人のタイムラインを含むグループのまとめも、グループに**残ります**(2026-12-09 決定)。残ったメンバーは保存期間まで見られます。登録を解除した人の個人のまとめと個人データ(アカウント・トークン・ログイン・個人の run)は、従来どおりすぐ削除します
- 紐付けたアカウント同士は、「切り替え」画面から再認可なしに切り替えられます(紐付けが所有証明のため)。ただし、切り替え先のアカウントでその端末からログインしたことがあり、その端末のログインが残っているときに限ります(別の端末のトークンは借りません)。それ以外と、紐付けていないアカウントは、従来どおり認可を経て切り替えます
- 即切り替えで入ったログインで「ログアウト」を押すと、そのログインだけを終えます。切り替え先のアカウントのトークン(この端末で以前ログインしたときのもの)や、ほかの端末のログインには触りません。この端末のトークンも終わらせたいときは、「ログイン中の端末」の一覧から終了してください
- 紐付けの意図はクッキーではなく、サーバー側の認可待ち(MiAuth のセッション / OAuth の state)に「押したアカウントとそのログインセッション」として記録します。紐付けが成立するのは、認可から戻ったブラウザが、押したときの生きているセッションのままで、認可したのが別のアカウントのときだけです(同じアカウントなら再認可)。途中でログアウト・切り替え・別のログインの開始・セッション切れがあると意図は消え、その認可は通常のログインとして扱います。以前の版の意図クッキー(`fedisum_group`)は読まずに削除します
- 紐付けが成立すると、紐付けられたアカウントへ bot の DM で知らせます(新しい端末からのログインのお知らせと同じ扱い。bot 未設定なら送りません)

## 毎日のまとめ

ログイン後のトップで「○時台」(1時間単位、サーバーの TZ)と対象(ホーム / ローカル / ホーム＋ローカル)を選ぶと、読んだかどうかに関わらず毎日その時間帯に直近24時間をまとめ、DM で送ります(bot なしなら Web の履歴に残るだけ)。

- 時間帯の始まりから1分ごとに確認して開始する。到着時刻は保証しない(LLM のレート制限待ちがあるため)
- 実行中の run があればその時間帯のうちは待って再試行し、時間帯を過ぎたらその日は飛ばす
- 「前回以降」の起点(last_until)は動かさない。ホーム / ローカルの毎日のまとめは `runs_per_day` に数えない
- ホーム＋ローカルの毎日のまとめは、設定時から手動1回分を確保し、実行時に使用する(確保できないときは設定を受け付けない)。設定解除すると手動1回分がもどる。失敗した分は返却し、その日は再予約しない。翌日の分は日替わりで確保し直す。対象を変えるか毎日のまとめを止めると予約は解放する
- allowed_hosts から外れたサーバーの利用者はその日を飛ばす
- 失敗した日は自動では再実行しない。プロバイダ障害やモデル変更で全員分が失敗すると、その日のまとめは欠けたままになる。管理者は `fedisum redaily` でその日の失敗分を手当てできる。失敗した run と同じ期間・対象で再送し、利用者の枠(`runs_per_day`)は消費せず、ホーム＋ローカル / グループの確保にも触らない。稼働中の `serve` が拾うので再起動は要らない。`-dry-run` で対象の一覧だけ表示、`-account @user@host` で1アカウント分だけ再送する。再送分は DM の見出しが「毎日のまとめ（再送）」になり、run の種別も `redaily` として残る

## まとめページ(`/s/{id}`)

- すべて `Cache-Control: private, no-store`
- 持ち主本人のログインが必須(秘密 URL だけでは開けない)。グループのまとめはメンバー全員が開ける。未ログインではログイン画面への案内、関係ないアカウントでは表示しない
- 目次: 話題・見逃すと惜しいノート・メンションへのページ内リンク。PC は右列に追従、スマホは見出しの下に折りたたみ
- ダウンロード: `?dl=md`(Markdown)/ `?dl=json`。ページと同じ閲覧条件で、ページに出ない情報は含まない
- ログインは署名クッキー + サーバー側のセッション(`session_days`、既定 30日)。ログアウトでサーバー側も無効になる。MiAuth も OAuth もログインを始めたブラウザでしか完了しない(state クッキー。OAuth の state は 10 分・1 回限り)

## 利用者向け API

自分のまとめをスクリプトなどから取得できる読み取り専用 API です。ログインしてトップのアカウント欄の「APIトークン」(`/tokens`)で個人用トークンを発行し、`Authorization: Bearer <トークン>` で送ります。平文は発行直後に1回だけ表示され、サーバーにはハッシュだけを保存します。有効なトークンはアカウントあたり10本まで、期限は発行時に 30日 / 90日 / 365日 / 無期限から選びます(既定365日)。失効は管理画面から即時に効きます。

- `GET /api/v1/me`: アカウント、今日のまとめ回数の残り、進行中の run、今使っているトークン
- `GET /api/v1/summaries`: 自分のまとめの一覧(新しい順、`?limit=` 既定20・上限50、`?cursor=` で続き)
- `GET /api/v1/summaries/{id}`: まとめの本文(JSON ダウンロードと同じ形に `id` を追加。雑まとめは本人の設定が ON のときだけ含みます)

他人のまとめと存在しない ID は同じ 404、期限切れは本人にだけ 410、未完成は 409 です。読み取りはトークン・アカウントごとに60回/分まで。ブラウザからは使えません(CORS は開けていません)。設計の詳細は `docs/API_DESIGN.md`。

## 主な設定(全体は spec/v1.md §9)

| キー | 既定 | 意味 |
|---|---|---|
| `runs_per_day` | 3 | 1人あたり直近24時間の上限(SIGHUP で再読み込み可) |
| `group_max_members` | 20 | グループ1つあたりのアカウント数上限。負で無制限。超えた既存グループはそのまま使え、新規参加だけ止まる |
| `group_enabled` | true | グループ機能のサーバー全体の on/off。false で画面・導線・グループ daily・即切り替えを止める(既存グループとまとめの閲覧は残る)。再起動で反映 |
| `max_period_days` | 7 | 期間の上限(日、SIGHUP で再読み込み可) |
| `icon_url` | `{base_url}/icon.png` | MiAuth の同意画面に出すアイコン。空なら同梱ロゴ |
| `chunk_notes` | 0(自動) | map 1回あたりのノート上限。0 なら map を担う先頭のプロバイダの `max_output_tokens` から決める(1500→75、2000→106、3000→168、10〜200)。出力が `max_output_tokens` で切れたチャンクは半分に分けて再実行する |
| `parallel` | 0(自動) | map で同時に送るリクエストの上限。0 ならプロバイダ構成から導出(下の「並行と分割」)。`1` で従来どおり1件ずつ |
| `log_level` | `info` | ログに出す最低レベル(`debug` / `info` / `warn` / `error`)。`debug` はリクエストごとの担当プロバイダ・所要時間・ペーシング待ちなどの詳細と、外部サーバーが返したエラー文の全文(4 KiB まで。info 以上では 200 文字)。ノート本文やトークンはどのレベルでも出ない |
| `session_days` | 30 | ログインの有効日数 |
| `retention.result_days` | 7 | まとめ(要約・元ノートの URL・抜粋)を、run の終了から何日で削除するか。過ぎたページは 410 |
| `retention.run_meta_days` | 30 | 本文なしの run 記録(状態・期間・件数・依頼者キー)を何日で削除するか。`result_days` 以上 |
| `retention.excerpt_chars` | 40 | まとめに残す各ノートの先頭文字数(1〜100)。CW 付きは CW の文言だけ |
| `retention.max_run_hours` | 24 | 作成からこの時間を過ぎても終わらない run(LLM 停止などで延期が続いたもの)を取り消す。DM は送らず、実行状況ページに表示 |
| `web.recommended` | notestock 1件 | 各ページのフッター「おすすめのサービス」に出すリンク(`name` / `url` / `description` の配列)。`[]` で非表示。URL は http / https のみ(起動時に検証) |
| `web.rel_me` | `[]` | 全ページの head に非表示の `<link rel="me">` として出す URL(https のみ、最大 8)。bot のプロフィール URL(例 `https://misskey.example/@fedisum`)を書くと、bot の補足情報に載せたこのサイトの URL が Misskey で認証済みになる(プロフィールを保存し直したときに検証。href は完全一致) |
| `web.about.text` | 組み込みの説明 | `/about`(全ページのフッターから「about」でリンク)の「このサービスについて」カードの中身を差し替える段落の配列。省略で組み込みの目的と役に立つ場面、`[]` で説明なし。仕様(1日の回数・最長期間・対象の公開範囲・外部 AI に送るか・保存日数など、設定から作る)は差し替えでは消えない。プレーンテキストで、http(s) の URL はリンク、段落内の改行は改行になる。合計 4000 字まで |
| `web.about.operator` | `""` | `/about` の「運営者」に出す名前(1行、100 字まで) |
| `web.about.links` | `[]` | 「運営者」に並べるリンク(`name` / `url` / `description`、http(s)、最大 8)。operator も links もなければ「運営者」欄は出ない |
| `web.about.bot` | `true` | bot モードのとき `/about` に bot アカウント(`https://{bot.host}/@{username}`)へのリンクと使い方を出す。username は起動時に bot のトークンで読む |
| `web.source_url` | 空 | フッターの「source」リンク先(http / https)。空ならリンクを出さない。リポジトリを公開したら設定する |
| `web.access_log` | `true` | HTTP リクエストごとに1行ログ(`msg=access` method / route / path / status / bytes / ms / ip)。`false` で出さない。クエリ文字列(MiAuth の session を含む)は出さず、パス中の ID は先頭4文字に縮める |
| `web.client_ip_header` | `""` | プロキシ越しのとき、クライアント IP を取るヘッダー(`CF-Connecting-IP`、`X-Real-IP`、`X-Forwarded-For` は先頭)。空なら TCP の接続元。すべてのリクエストがそのプロキシを通る場合だけ設定する(偽装できるため) |
| `allowed_hosts` | `[]` | 使えるサーバー(小文字で比較) |
| `allow_private_hosts` | `false` | 非公開アドレスに解決する Misskey サーバーへの接続を許可する(SSRF ガードを外す)。ローカル開発・LAN 内自己ホスト用。通常は `false` のまま |
| `bot.max_mention_age` | `"24h"` | これより古いメンションは処理しない |

### 設定の再読み込み(SIGHUP)

`serve` は再起動せずに `max_period_days` と `runs_per_day` を変えられます。設定ファイルを書き換えて `kill -HUP <pid>`(systemd なら `ExecReload=/bin/kill -HUP $MAINPID` を書いて `systemctl reload fedisum`)。

- 起動時と同じ検証を通ったときだけ反映。失敗したら旧設定のままエラーログ
- ほかのキー(`listen`・`base_url`・`db`・`providers`・`bot.*`・`retention.*` など)と環境変数の秘密は再起動が必要。変わっていれば反映せず、警告ログにキー名だけ出す(値は出さない)
- 新しい値は以後に始まる run から。作成済み・実行中の run の期間は開始時に決まっていて変わらない
- cron の `work` は起動のたびに設定を読むので、次の起動から反映

## 接続とリソースの上限(2026-12-08)

設定項目は無く、すべて固定値です。

- HTTP サーバー: ヘッダーの読み取り 10 秒、本文込みの読み取り 30 秒、応答の書き込み 60 秒、keep-alive のアイドル 60 秒、ヘッダーは 64 KiB まで。`POST /login` だけは本文を読んだあとで書き込みの期限を延ばす(サーバーの判定に最大 30 秒かかるため)
- 外部サーバー(Misskey・Mastodon 系・ログイン判定)への接続は、`allow_private_hosts` ごとに 1 つの接続プールを共有する(アイドル接続は全体 64・ホストごと 4、90 秒で閉じる)
- 外部サーバーが返すエラー文は、`runs.error` と info 以上のログでは 200 文字まで(改行などは空白 1 つに)。全文は debug ログにだけ 4 KiB まで出す。`runs.error` 自体も 500 文字で頭打ち
- 要約の使用量の集計(ログの `run llm usage`)は、ランが失敗・取り消し・削除・別プロセスでの要約で終わったときにも捨て、24 時間更新の無いものも掃除で捨てる

## データの保持(spec/v1.md §16)

- ノートの本文は保存しない。まとめに残すのは、話題ごとの要約と、元ノートの URL・先頭 `excerpt_chars` 文字(既定 40、改行と MFM を除去、`@` `#` `$[` は全角にして無効化。CW 付きノートは CW の文言、空なら「(CW)」)・投稿者(`@user@host`、表示名は保存しない)だけ
- 取得したノート・チャンク・map 結果(中間データ)は run が終わった(done / failed)時点で削除
- 延期が続いて作成から `retention.max_run_hours`(既定 24時間)たっても終わらない run は取り消す(failed、中間データ削除、1日の上限には数えない。配信待ちの run は除く)。DM は送らず、Web の実行状況ページに「取り消しました。もう一度お試しください」と出す。さかのぼって読みたい人向けの [notestock](https://notestock.osa-p.net/) は、各ページのフッター「おすすめのサービス」にリンク(`web.recommended`)
- まとめは run の終了から `retention.result_days`(既定 7日)で削除し、ページは「期限切れ」(410)。本文なしの run 記録は `retention.run_meta_days`(既定 30日)で削除
- 登録解除(bot の「登録解除」、Web の「登録を解除してデータを削除」ボタン)と、有効なトークンが無くなったとき(全端末のトークンが 401)は、アカウント・トークン・ログインセッション・その人の個人のまとめ・中間データをすぐ削除(実行中の run も取り消し)。登録解除ではトークンをサーバー側でも取り消す。1日の上限の記録(`run_quota`、48時間)は残す
- ただし、その人のタイムラインを含む**グループのまとめは残す**(2026-12-09 決定)。グループのまとめはグループのもので、残ったメンバーが保存期間(`retention.result_days`)まで見られる。主アカウントが登録解除したときは、最も長くいるメンバーに引き継ぐ。最後の1人が抜けてグループが解散するときだけ、グループのまとめも削除する(詳しくは「グループ」と `docs/GROUP_DESIGN.md`)。グループ機能が有効なサーバー(`group_enabled`、既定 `true`)では、トップの「登録の解除」の説明・解除後の画面・about・bot の返事と help に「参加していたグループのまとめは残ります。」と出る(無効なら出ない)
- bot が送ったダイレクト投稿は Misskey 側に残る(fedisum からは消さない)。fedisum に他のユーザーの投稿を消す機能は無いので、登録解除の説明・解除後の画面・bot の返事・まとめの削除画面ではダイレクト投稿に触れない(2026-12-09 決定)
- 解除後の画面と bot の「登録解除」の返事では、トークンについて「アクセストークンは、{`app_name`}側から取り消します。もし残っている場合は、ご利用のサーバー側で消してください。」と案内する
- 投稿者があとで消したノートも、まとめの期限までは URL と抜粋が残る
- Mastodon 系サーバーへの fedisum のアプリ登録(`oauth_apps`)は、そのホストにアカウントも進行中のログインも取り消し待ちのトークンも無ければ、登録から 30 日で削除(次にログインする人がいれば登録し直す)。`fedisum gc -dry-run` にも出る
- SQLite は `journal_size_limit` を 64 MiB にし、掃除のあとに `wal_checkpoint(TRUNCATE)` で `-wal` ファイルを 0 に戻す(export などの読み取り中で進まなければ次の掃除で再試行)。DB 本体のファイルは削除しても縮まない(必要なら停止中に `VACUUM`)
- 掃除は `serve` / `work` の起動時と以後 10分ごと(`store.Cleanup`)。2026-11-28 より前のまとめは起動時に新形式へ変換(本文・`match` は捨てる)、読めないものは削除
- 旧設定の `keep_raw_days` は無視(廃止)。`fedisum reduce` は終わった run には使えない(中間データが無いため)

## サーバーの引っ越し(export / import / freeze、spec/v1.md §22)

```sh
fedisum export -config fedisum.json -o dump.jsonl.gz      # 稼働中でよい(1つの読み取りスナップショット)
fedisum import -config fedisum.json -i dump.jsonl.gz      # 空の DB に投入。全部入るか何も入らないか
# ssh で直接運ぶ
ssh old 'fedisum export -config /etc/fedisum.json -o -' | ssh new 'fedisum import -config /etc/fedisum.json -i -'
# Docker: 旧は稼働中のコンテナで exec(scratch イメージなのでフルパス)、新は起動前に run で import(-T でバイナリを壊さない)
ssh old 'cd fedisum && docker compose exec -T fedisum /usr/local/bin/fedisum export -config /etc/fedisum/fedisum.json -o -' \
  | ssh new 'cd fedisum && docker compose run --rm -T fedisum import -config /etc/fedisum/fedisum.json -i -'
```

- **export のファイルには利用者のハンドル・まとめ・ノートの URL と抜粋・暗号化したトークン・API トークンのハッシュが入る。** `-o FILE` は 0600 で作る。秘密として保管し、運び終えたら消す。API トークンは引っ越し先でもそのまま使える(漏れた export から復旧する場合は `import -skip-api-tokens` で取り込まない)
- 運ばないもの: ログインセッション(移行先でログインし直し)、MiAuth・OAuth の途中、保持期限を過ぎた行、freeze の印とメッセージ。実行中の run は中間データごと運んで移行先で続きから(`import -drop-active` なら失敗扱い・回数外。配信待ちの run は除く)。bot のメンション位置・処理済みメンション・DM の送信状態も運ぶので、二重返信・二重 DM はしない
- import は既定で空の DB だけ(`-replace` で全部消してから)。ファイルが途中で切れていたり壊れていたりしたら何も書かない。新しい版の export(知らない列・表)は拒否。export の形式は版 4 で、版 3(スキーマ版 5 の前)のファイルも読み込める(足りない表・列は既定値で補う)
- 移行先の `FEDISUM_SECRET` / `FEDISUM_SECRET_PREVIOUS` に、ファイルの暗号の鍵がすべて無ければ拒否。鍵も変えるなら、旧い鍵を `FEDISUM_SECRET_PREVIOUS` に入れて import → `fedisum rekey`
- `base_url` が旧サーバーと違うと警告(送信済み DM のまとめ URL が切れる)。同じドメインのまま移す前提
- 移行先は `serve` を起動する前に import する(bot が起動時にメンション位置を書くと空の DB でなくなる)

### 切り替え手順(freeze)

1. 移行先を用意する(同じ `base_url` のドメインで。`serve` はまだ起動しない)
2. 旧で `fedisum freeze`: ワーカーは run を取らず、bot はメンションを読まず、Web は閲覧だけ(POST とログインは 503 のメンテナンス画面。テーマ切替とログアウトは可)。全ページのロゴの下に「メンテナンス中」の帯が出て、変更系のボタンは押せなくなる。実行中のステップが終わるまで最大 `-wait`(既定 20分)待ち、終わらなければ終了コード 1(凍結は続く)
   - `-message "21時ごろ再開予定です。経過は https://… で"` で帯に管理者からのメッセージを出せる(200字まで。http/https の URL はリンクになる)。`-message` なしで freeze をやり直すとメッセージは残り、`-message ""` で消える。unfreeze で消える。export には入らない
3. export | import(上の例)
4. DNS / リバースプロキシを移行先に切り替え、移行先で `serve` を起動
5. 旧を停止。中止するときは旧で `fedisum unfreeze`

Docker: `docker compose exec fedisum /usr/local/bin/fedisum freeze -config /etc/fedisum/fedisum.json -message "21時ごろ再開予定です"`

## 鍵のローテーション(spec/v1.md §22.3)

`FEDISUM_SECRET` は現行の鍵(暗号化と署名)。引退させる鍵は `FEDISUM_SECRET_PREVIOUS`(カンマ区切り)に入れると、復号とクッキーの検証にだけ使われる。

1. `FEDISUM_SECRET` を新しい鍵(`fedisum genkey`)、`FEDISUM_SECRET_PREVIOUS` を旧い鍵にして再起動
2. `fedisum rekey`(稼働中に 100 行ずつ再暗号化。中断しても再実行で続きから)。漏洩が疑われるときは `--logout-all` で全ログインセッションも削除
3. `fedisum rekey -check` が `all stored secrets use the current key` を出す(旧鍵の値が残っていれば終了コード 1)のを確かめる
4. `FEDISUM_SECRET_PREVIOUS` を外して再起動(旧鍵で署名されたクッキーはここで無効になり、ログインし直しになる)

Docker では `fedisum.env` を書き換えて `docker compose up -d --force-recreate`、rekey は `docker compose exec fedisum /usr/local/bin/fedisum rekey -config /etc/fedisum/fedisum.json`(scratch イメージなのでフルパス。環境変数は env_file から入る)。

鍵の交換は Misskey のトークン漏洩の対策にはならない(漏洩時は Misskey 側でトークンを取り消し、再ログインしてもらう)。

## 管理コマンド(状態確認、spec/v1.md §25)

稼働中の `serve` の横でそのまま使える読み取り専用のコマンド。

```sh
fedisum status   -config fedisum.json            # 全体の要約。終了コード 0 正常 / 1 警告 / 2 異常
fedisum runs     -config fedisum.json -state failed -since 48h
fedisum runs show -config fedisum.json RUN_ID    # チャンク・フォロー先の進み具合(本文なし)
fedisum llm      -config fedisum.json            # プロバイダの設定と停止状態(429 / 401 でいつまで止まっているか)
fedisum tokens   -config fedisum.json            # トークン取り消しキュー
fedisum bot      -config fedisum.json [-online]  # 最終ポーリング、DM の失敗、1日の上限に達した人数
fedisum accounts -config fedisum.json [-host mi.example]
fedisum accounts show -config fedisum.json @user@host
fedisum hosts    -config fedisum.json            # サーバーごとの利用者数・失敗率(allowed_hosts の判断材料)
fedisum gc -dry-run -config fedisum.json         # 次の掃除で消える件数(何も消さない)
fedisum doctor   -config fedisum.json [-online]  # 設定・環境変数・DB、-online でプロバイダのモデル一覧と bot トークン
```

Docker: `docker compose exec fedisum /usr/local/bin/fedisum status -config /etc/fedisum/fedisum.json`

- DB は読み取り専用で開き(SQLite `mode=ro`、`query_only`)、マイグレーションも掃除もしない。DB のファイルが無ければ作らずに失敗する。1文ずつ短く読み、長いトランザクションを取らない。runs 表は索引(状態・終了時刻・所有者)を通して読み、全件は走査しない(`gc -dry-run` だけは掃除と同じ条件で数えるので、掃除と同じだけ読む)
- `-online` を付けた `bot` と `doctor` だけが外へ通信する(netguard 経由。プライベートアドレスへは `allow_private_hosts` か `"local": true` のプロバイダのときだけ)。`doctor -online` はモデル一覧(`GET base_url/models`)を取るだけで、生成はしない
- ノートの本文・まとめ・トークン・秘密の値は表示しない。トークンは端末のラベルと時刻だけ、API キーと bot トークンは環境変数名と「設定済みかどうか」だけ。run のエラーは分類(`rate_limit`・`auth`・`server_5xx`・`timeout`・`llm_budget` など)で示し、`runs show` は応答本文の抜粋を除いた文を出す
- アカウントは既定で `@user@host`。`-redact` で `~` と 10 桁のハッシュにする(`FEDISUM_SECRET` があればそれを鍵にするので毎回同じ値になり、公開のハンドルから逆算できない。無ければ実行ごとに変わる)。サーバー名(hosts)は伏せない
- 出力は表か `-json`(どのコマンドも)。時刻はサーバーのタイムゾーン(`TZ`、Web と同じ)で表示し、JSON はオフセット付きの RFC 3339
- 設定は `check` と同じく秘密の環境変数なしで読める(`-online` の確認にだけ要る)

### status の判定と閾値

| 項目 | 既定 | フラグ |
|---|---|---|
| work ループの heartbeat の古さ | 3分で警告、15分で異常(未記録は OK) | `-work-warn` `-work-crit` |
| bot の最後の成功ポーリング(bot 設定時) | 5分で警告、30分で異常(未記録は OK、失敗だけの記録は警告、freeze 中は判定しない) | `-bot-warn` `-bot-crit` |
| 期間内の失敗 run | 1件で警告 | `-failed-warn` `-failed-crit`、期間は `-since`(既定 24h) |
| 最も古い未完了 run | 1時間で警告、6時間で異常 | `-stuck-warn` `-stuck-crit` |
| 待っている未完了 run の数 | 判定しない | `-queue-warn` `-queue-crit` |
| LLM | 段(map / reduce)の全プロバイダが停止中で警告、全部が無効化(401/403 など)で異常 | なし |
| スキーマ | 未適用のステップで警告、DB の方が新しい・DB が読めないと異常 | なし |
| freeze 中 | 警告 | なし |

閾値は 0 で無効。監視(cron や Nagios 系)からは `fedisum status -config … >/dev/null; echo $?` で使える。

### heartbeat

`serve` と `work` の work ループは 30秒ごとに bot_state の `hb_work`(時刻・`serve` か `work`・pid・版・最後の掃除の時刻)を書く。bot はメンションを読むたびに `hb_bot_ok`(成功)か `hb_bot_err`(失敗の時刻と分類。文面は書かない)を書く。どれもスキーマ版は変えず、export しない(freeze の印と同じくサーバーごと)。まだ一度も書かれていない heartbeat(新しい DB や、この版より前の `serve` が動いている間)は、ほかの存在しないキーと同じくデータ 0 件として扱い、status は「not recorded yet(未記録)」と表示して OK にする(終了コード 0)。一度でも書かれたあとに古くなったものは、上の閾値で警告・異常にする。bot が失敗だけを記録している(`hb_bot_err` だけがある)ときは警告にする。

### 記録していないもの

- プロバイダごとの今日のリクエスト数・429 / タイムアウトの件数(日ごとの集計は持たない。ログの `run llm usage` 行にある)
- run がどのプロバイダで処理されたか
- サーバーに拒否された(4xx)・1日失敗し続けて諦めたトークン取り消しの件数(キューから消える。ログにある)
- チャンクごとの再試行回数(run の再試行回数 `attempts` だけ)

## 未実装(次にやること)

- MySQL / PostgreSQL のバイナリ設定での接続(どちらも `store.OpenDB` で組み込み利用する形では実 DB 確認済み: MariaDB 11.4 / MySQL 8.4 と PostgreSQL 16.2 (pgx / lib/pq) で migrate・upsert・claim の競合・export/import・rekey・freeze・登録解除まで。MySQL で組み込むときは DB を utf8mb4 で作ること(照合順序は utf8mb4_bin 推奨。`_ci` だと ID 比較が大小を区別しない)。DSN に `clientFoundRows=true` を付けないこと(claim の RowsAffected 判定が壊れる))
- AI 学習拒否フラグでの著者除外(`preventAiLearning` は本人にしか見えず、API では判定不可)
- Mastodon 系ログインの実サーバー確認(偽サーバーの試験のみ。kmyblue の実サーバーで確認予定)。スキーマ版 2(端末ごとのトークン)と版 5(複数ソース run の土台、`run_notes` の主キー再構築を含む)、版 6(`group_members.target` の補完・紐付けの意図の列・即切り替えのログインの印)の MySQL / PostgreSQL 実 DB での確認
- Misskey の自己失効(`i/revoke-token`)は develop で確認した API。リリース版で 4xx になる場合は取り消しを諦め、古いトークンはサーバーの連携アプリ一覧に残る

依存とサプライチェーンの方針は SUPPLY_CHAIN.md を参照。

## LLM プロバイダの設定(`providers[]`)

| キー | 意味 |
|---|---|
| `name` / `base_url` / `model` | 名前(DB の状態のキー)、OpenAI 互換のベース URL、モデル。`base_url` の中の `${VAR}` は環境変数で展開されます(例: Cloudflare Workers AI の `https://api.cloudflare.com/client/v4/accounts/${CLOUDFLARE_ACCOUNT_ID}/ai/v1`)。展開されるのは `providers[].base_url` だけです。未設定・空の変数があると起動しません。`fedisum check` では未設定は警告で、展開した値は表示しません(未展開の形で出します) |
| `api_key_env` | API キーを入れた環境変数名(キーは設定ファイルに書かない) |
| `local` / `json_mode` | このホストで完結するか / `response_format: json_object` を送るか |
| `no_training` | 送った内容を学習に使わないことが保証されるプロバイダか(運営者の自己申告)。全プロバイダに付けると、about の AI 学習拒否設定 (preventAiLearning) に関する項目を出さない。既定は `false` で項目を出す |
| `reasoning_effort` | 推論量(`reasoning_effort`)の送信: `auto`(既定。既知のホストとモデルの組だけ自動で送る。現在は `api.groq.com` の `gpt-oss` 系に `low`。それ以外には何も送らない)/ `off`(送らない)/ `none` / `minimal` / `low` / `medium` / `high`(書いたとおり送る)。モデル名だけでは判定しない(パラメータを知らないサーバーは 400 を返しうる)。gpt-oss に `none` は送れない(400。`fedisum check` が警告)。自動で送るものは `fedisum check` の表に `low (auto)` と出て、起動時ログ `llm reasoning_effort preset` にも出る |
| `extra_body` | 要求の本文にそのまま合成するオブジェクト。プロバイダ固有の指定用(OpenRouter / NanoGPT の `provider` による ZDR 固定、`reasoning` や `chat_template_kwargs` による推論オフなど)。fedisum 自身が書くキー(`model` / `messages` / `temperature` / `max_tokens` / `response_format` / `reasoning_effort` / `stream`)は書けず、設定の検証で弾く |
| `max_input_tokens` / `max_output_tokens` / `timeout_sec` | 1リクエストの入力上限(既定 6000)・出力上限(既定 1500)・タイムアウト(既定 180)。`tpm` があるときの入力上限は `min(max_input_tokens, tpm − max_output_tokens)`(先頭のプロバイダではチャンクの大きさもこれで決まる) |
| `rpm` | 1プロセス内で次の送信まで 60/rpm 秒あける(0 = あけない) |
| `tpm` | 1プロセス内で、t トークン(推定入力 + max_tokens)送ったら次まで 60×t/tpm 秒あける |
| `ratelimit` | 429 の読み方: `auto`(既定。`base_url` のホストで判定: `generativelanguage.googleapis.com` → gemini、`api.mistral.ai` → mistral、他 → openai)/ `openai` / `gemini` / `mistral` |
| `reset_tz` | そのプロバイダの日次リセットのタイムゾーン(IANA 名)。理由の分からない 429 の待ちはこの0時を越えない。既定 UTC、Gemini は `America/Los_Angeles` |
| `backoff_base_sec` | 理由の分からない 429 の最初の待ち(既定 60)。続くたびに倍、最大 1日、ただし次のリセット時刻まで |
| `stages` | 担当する段階: `["map"]`(チャンクごとの要約だけ)/ `["reduce"]`(話題の統合だけ)。省略で両方。どちらの段階にも最低1つのプロバイダが必要 |
| `use_when_wait_over_sec` | 控えの門。前の無条件プロバイダの予想待ち(空くまでの時間 + 待ち行列 ÷ 処理率。処理率は `rpm` / `tpm` の間隔、無ければ同時実行数 ÷ 応答時間の移動平均)がこの秒数を超えたときだけ使う。控え全部に付けると、本命が実行中の間は待って、本命が止まったときだけ控えへ回る真のフォールバック順になる。待ち件数は未処理チャンクを含むので、しきい値は1 run 分の列の予想待ち(例: 1000ノート・応答10秒・同時実行1なら約60秒)より大きく取る(例 120)。さらに大きな値(例 600)は列が長いときだけ開く急増用の門で、控えごとに段階を付けられる。0(既定)= 常に順番どおり使う |

`fedisum.example.json` の最後の `cf-gemma` は、`${CLOUDFLARE_ACCOUNT_ID}` の展開の例を兼ねた控えです。使わない場合は providers から消してください(残すと `CLOUDFLARE_ACCOUNT_ID` と `CF_API_TOKEN` の両方が必要になります)。

### 並行と分割(2026-12)

プロバイダは上から順に見て、送れるもの(止まっておらず、`rpm` / `tpm` の間隔が空いていて、同時実行の枠も空いている)に送ります。map は複数のチャンクを同時に、別々のプロバイダへ送ります。

- **大きさは先頭で決まる**: チャンクの大きさ(入力上限と、`chunk_notes` 自動のノート数)と reduce に渡す話題の量は、その段階を担う最初のプロバイダ(`use_when_wait_over_sec` の付いていないもの)の枠で決まります。並び順が「主担当」の宣言です。入力や出力の枠が足りないプロバイダには、その要求は送りません
- **非対称分割**: 先頭に合うプロバイダが全部埋まっていて、小さいプロバイダが空いているときは、チャンクの先頭からそのプロバイダに入る分だけを切り出して送り、残りは次に空いたプロバイダへ回します。reduce は割りません(入力が収まらないプロバイダは使わず、先頭が空くのを待ちます。話題を落としてまで小さいプロバイダには回しません)
- **同時数は導出**: プロバイダごとの同時実行は、`rpm` / `tpm` の無いもの(ローカルなど)は 1、あるものは応答時間の移動平均 ÷ 開始間隔(最大 4)。1ステップで同時に飛ばす map の合計は最大 6(`parallel` で下げられる)。開始間隔は `rpm` / `tpm` の枠ちょうどではなく1割長く空ける(送信の揺らぎで境界を踏んで 429 になるのを避けるため。`rpm` は整数なので 1.8 のような指定ができない分)。429 の停止はこれまでどおり守る
- **ステップ**: map の1ステップは 60秒まで新しい送信を始め、飛行中のものを待って終わります(他の run の順番が来る)。続きは次のステップで、空き時刻まで延期されるだけで sleep はしません。結果はチャンクの番号ごとに保存するので、同じチャンクなら完成するまとめは1件ずつ送った場合と同じです
- **失敗時**: 429 / 401 / 403 / 402 / モデル消失のプロバイダは止めて(DB に記録)他へ回し、5xx や通信エラーのプロバイダはそのチャンクだけ外して他で再試行します。全プロバイダが待ちなら、一番早い空き時刻まで run を延期します
- **複数プロセス**(serve + cron の work)では、間隔と同時実行数はプロセスごとに数えるので、合計はプロセス数倍になり得ます(超過は提供元の 429 で止まる。従来と同じ割り切り)
- フォロワー限定ノートを含むチャンクと、その run の reduce は `local: true` のプロバイダだけが担います(並行時も同じ)

`use_when_wait_over_sec`(控えの門)は、定額の本命+従量・無料の控えという構成で並び順を真のフォールバック順にするために使います。そこに来た時点で「待ち行列を、それより上の条件なしプロバイダだけで捌いたら何秒待つか」を見積もり、しきい値を超えたときだけ使います。

```
予想待ち = (上のプロバイダが空く一番早い時刻 − 今) + 待ち件数 ÷ (上のプロバイダの処理率の合計)
処理率 = rpm / tpm の開始間隔の逆数。間隔が無ければ同時実行数 ÷ 応答時間の移動平均
待ち件数 = 全 run の未処理 map チャンク数 + map/reduce 中の run 数(reduce 1回分ずつ)
```

- 間隔が無く、応答時間もまだ測れていないプロバイダ(起動直後など)は処理率 0 として数え、その分は空き時刻だけで判断する。しきい値以下なら控えは使わず、上が空くまで延期
- 控えはチャンクの大きさを決めない

### 例: Mistral + Groq の無料枠(fedisum.example.json、構成案C)

例の設定は Mistral 2モデルと Groq 3モデルを全部常に参加させる構成です(docs/MODEL_ASSIGNMENT_DESIGN.md 2.3 節。構成案C の Mistral 3モデルのうち `open-mistral-nemo` は外しました。下の注記)。並び順は 14b → 120b(reasoning_effort low、reduce 専用)→ 8b → qwen → 20b です。map は 14b → 8b → qwen → 20b(20b は枠が詰まったときの補助)、reduce は 14b → 120b → 8b → qwen の順に試します。120b は map で話題を落とすことがあったため reduce に回し、reduce では 8b より入力話題を多く拾いました(2026-12-06 の評価)。

| name | model | 担当 | rpm / tpm | 入力 / 出力 | reasoning_effort |
|---|---|---|---|---|---|
| `mistral-14b` | `ministral-14b-latest` | map + reduce(先頭) | 2 / - | 12000 / 3000 | - |
| `mistral-8b` | `ministral-8b-latest` | map + reduce(2番手) | 2 / - | 12000 / 3000 | - |
| `groq-120b` | `openai/gpt-oss-120b` | map + reduce(3番手) | 30 / 8000 | 5500 / 2500 | low(自動) |
| `groq-qwen` | `qwen/qwen3.8-27b` | map + reduce(4番手) | 30 / 8000 | 5500 / 1500 | 送らない(Groq の既定 none) |
| `groq-20b` | `openai/gpt-oss-20b` | map(枠が詰まったときの補助) | 30 / 8000 | 5500 / 1500 | low(自動) |

- チャンクは先頭の Mistral の大きさ(本文約 11,100 トークン、168 ノートまで)で作り、Mistral が埋まっている間は Groq がチャンクを割った小さい側を受け持ちます(本文約 4,600 トークン。ノート数の上限は出力枠から 120b が 137、qwen / 20b が 75)。reduce は 14b → 8b の順で、どちらも間隔待ちのときは入力が 5,500 トークンに収まる場合だけ 120b → qwen が担います
- 評価(2026-12-06、同じ入力): 8b は map・reduce とも 14b とほぼ同等。120b low は reduce で 14b と同等以上(話題 9〜10、notable 5/5)。qwen は reduce で使えるがまとめが強め(6〜7 話題)。20b low は JSON・網羅率は良いが話題が粗く「その他」に寄るため、8b / 14b の代わりではなく補助
- Groq の数値(30 RPM / 8,000 TPM、ほかに 1日 1,000 リクエスト・200,000 トークン)は公式の Free プランの表(https://console.groq.com/docs/rate-limits 、2026-12-06 確認)。`qwen/qwen3.8-27b` は Preview モデル(予告なく終了しうる。https://console.groq.com/docs/models)。組織ごとの実際の値は Groq の Limits ページが正
- Groq の 1日の上限(TPD 200,000 / モデル)は fedisum では数えていません。使い切ると 429 で止まり、残りは Mistral だけで進みます
- **要確認**: Mistral の `rpm: 2` は repo での実測(2026-11)。公式は数値を公開しておらず、Admin panel → API → Rate limits の値が正(https://docs.mistral.ai/admin/billing-usage/usage-limits)。同ページは「Free mode は API を含まない(402)」としており、Free で使えるかどうか自体も組織の状態次第です
- `open-mistral-nemo` は例に入れていません。open-mistral-nemo は現在 ministral-8b に転送され、枠も共有する(2026-12-06 実測)ため、`mistral-8b` と並べても開始枠は増えません。公式のモデル一覧でも 2026-07-31 廃止扱いで、`/v1/models` にも載っていません(2026-12-06 確認)
- gpt-oss は推論(reasoning)トークンが `max_output_tokens` に含まれます。Groq の既定(medium)では推論で枠を使い切り、Groq は `finish_reason: length` ではなく 400 `json_validate_failed` を返していました(2026-12-06 の測定からの推定。400 の応答に usage が無く直接は確かめられない)。そのため `base_url` が `api.groq.com` の gpt-oss には `reasoning_effort: "low"` を自動で送ります(`reasoning_effort` の設定で上書き・`off` で無効化)。low では推論が出力の 10〜46% に収まり、400 は 0 件でした。120b の出力枠 2500 は reduce の応答(low でも 1500 の 77〜92% を使った)に余裕を持たせるためで、入力枠は `min(5500, 8000 − 2500) = 5500` のまま変わりません。出力が切れたときはチャンクを半分に分けて再実行します
- reduce の応答で `notable` の要素がオブジェクトでない(gpt-oss が `""` を混ぜた例がある)ときは、その要素だけ捨てて読みます
- `max_input_tokens` / `max_output_tokens` は fedisum 側の1回あたりの上限で、モデルの文脈長(Ministral 256K、Groq 131K)ではありません
- ローカルの LLM(Ollama / llama.cpp など)を使うときは `"local": true` のプロバイダを足します。先頭に置けば大きさを決める主担当になり、後ろに置けば空いたときに順番で使われます。`include_followers: true` のフォロワー限定ノートは local のプロバイダだけが扱います(旧例の `{"name": "local", "base_url": "http://127.0.0.1:11434/v1", "model": "qwen3:30b-a3b", "local": true, "json_mode": true, "max_input_tokens": 12000, "timeout_sec": 600}` など)

### モデル名の変更・廃止

- モデル名は `model` の文字列だけなので、変わったら書き換えて再起動(`providers` は SIGHUP の対象外)。レート制限の状態は `name` に紐づくので、`name` を変えなければ引き継ぐ
- `-latest` などの別名は提供元の更新に自動で追従するが、中身が黙って変わる(JSON の安定性や要約の質が変わりうる)。固定したいときは日付付きの ID を書く
- モデルが無くなったとき(404、または 400 で `invalid_model` / `model_not_found` / `Invalid model` などを含む応答)は、401/403 と同じく 1日止めて警告ログ `llm provider stopped for a day (check key, model name, access and balance)`(reason `model not found (renamed or retired?)`)を出し、次のプロバイダへ回す。すべて止まったら依頼者に一度だけ「遅れている」と通知し、ジョブは延期。応答本文は保存しない
- 起動時と以後 24時間ごとに各プロバイダの `GET {base_url}/models` を確認し、設定のモデルが一覧に無ければ `llm model not in the provider's model list: it may have been renamed or retired`、廃止予定日が載っていれば(Mistral の `deprecation`)`llm model is scheduled for retirement`(`retires` と `replacement`)を警告ログに出す。別名(`aliases`)と `models/` 接頭辞は一致とみなす。一覧の無いサーバー(ローカル等)は debug ログだけ。一覧に無くても応答するモデルがある(2026-12-05 時点の Mistral の `open-mistral-nemo`。ただし open-mistral-nemo は現在 ministral-8b に転送され、枠も共有する(2026-12-06 実測))ので、警告は「廃止の可能性」の意味で、送信は止めない
- 複数のプロバイダを並べておけば、主のモデルが消えても要約は止まらない(止まったプロバイダは 1日使われず、他が受け持つ)

止める時刻の決め方:

- 送る前に DB の `until` を読み、過ぎていなければ送らず次のプロバイダへ(全部だめならジョブは一番早い時刻まで延期)。`rpm` / `tpm` の間隔はプロセス内のメモリだけで管理し、DB には書かない(別プロセスとの合計の超過は 429 で分かる)
- 429 の解釈
  - gemini: `QuotaFailure` の `quotaId` に `PerDay` / `Daily` → 次の太平洋時間0時まで(`retryDelay` は無視)。`PerMinute` → `RetryInfo.retryDelay`。`quotaValue: "0"` / `limit: 0` → そのモデルは使えないので 1日止めて警告ログ。OpenAI 互換エンドポイント(`/v1beta/openai`)の配列で包まれた形も読む
  - mistral: `x-ratelimit-limit-*` が 0(Free mode の主要モデル)→ 1日止めて警告ログ。`x-ratelimit-remaining-tokens-month` が 0 → 月の枠切れ(リセット日時が応答にないので 1日止める)。`Retry-After` があればそれ。`x-ratelimit-remaining-<req|tokens>-<窓>` が 0 → その窓の長さ(10秒・1分など)。どれもなければ(容量不足 3505 / 3801 を含む)下のバックオフ
  - openai(汎用): `Retry-After`(秒または HTTP-date)、`retry-after-ms`、`x-ratelimit-reset-requests` / `x-ratelimit-reset-tokens`(残り 0 の方を優先)
  - どれでも分からない 429: 60秒 → 120 → 240 … と倍にし、最大 1日、ただし次のリセット時刻(`reset_tz` の0時)で頭打ち。成功すると回数は 0 に戻る
- 401 / 403 は 1日止めて警告ログ(キーの誤り・権限なし)。402 も同じく 1日止める(残高・枠の枯渇。プリペイドの使い切り、キーの月上限、無料枠の終了など。補充すれば停止が明けたときに自然に戻る)
- DB(`llm_state`)に書くのは状態が変わるときだけ: 429 / 401 / 403 / 402 を受けたときと、理由の分からない 429 のあと最初に成功したとき(回数を 0 に戻す)。普段の成功では書かない
- 旧版の `rpd` / `tpd`(日次の回数カウント)は廃止し、設定にあっても無視する。日次枠は 429 の解釈で扱う

## Bot モード

設定に `bot` を書くと、`serve`(または cron の `work`)が bot アカウントへのメンションを `notes/mentions` でポーリングします(WebSocket 不使用、依存追加なし)。

- bot アカウントのアクセストークンは「設定 → API」で発行し、権限は `read:account` と `write:notes` のみ。環境変数 `FEDISUM_BOT_TOKEN`(`token_env` で名前変更可)で渡す
- 登録済みなら、まとめは**メンションした本人のトークンで本人の HTL から**作る。bot アカウントは起動のきっかけと返信だけを担い、他人の HTL は読まない
- 未登録なら登録リンクを返す
- 本人の特定は (ホームサーバー, username)。リモートユーザーは自分のサーバーの MiAuth 登録リンクへ案内される
- 返信はすべて `specified`(本人だけに見える)でメンションへのリプライ。bot 起動の実行は通知(`notifications/create`)を送らず、返信で完了を知らせる
- 初回起動時はそれまでのメンションを処理しない。処理済みメンションは DB に記録し二重返信を防ぐ
- 返信に失敗したメンション(429・5xx・通信エラー)は次のポーリングでやり直す(4xx は諦めてログに残す)。`bot.max_mention_age`(既定 `"24h"`)より古いメンションは処理しない(長く止めたあとに溜まった分をまとめて処理しない)
- 期間はメンションを書いた時刻(`createdAt`)まで。トリガーのメンションが消えていたら返信先なしで本人に送る

| メンション例 | 動作 |
|---|---|
| `@sum まとめ` / `summary` | 登録済みならジョブ開始→完了時にリンク付きで返信。未登録なら登録リンク |
| `@sum 3時間分まとめて` | 期間を指定(「前回以降」の代わりに直近3時間。上限 `max_period_days`) |
| `@sum help` | 使い方 |
| `@sum 登録解除` / `unregister` | アカウント・トークン・まとめ(実行中を含む)をすぐ削除。グループのまとめはグループに残る。bot の DM は残る |

コマンドは**メンション全体がコマンドのときだけ**動きます(メンション・URL・期間・「直近」「の」「を」などのつなぎ・句読点を除いた残りが、下の語と丁寧な語尾だけ)。「まとめありがとう」や「削除された投稿のまとめ」では動きません。

| コマンド | 語 |
|---|---|
| まとめ | `まとめ` `要約` `サマリー` `サマリ` `summary` `summarize` `sum`(語尾 `て` `して` `してください` `お願いします` `please` など可) |
| ヘルプ | `help` `ヘルプ` `使い方` |
| 登録解除 | `登録解除` `unregister` `forget me` |

それ以外のメンション(bot の返信へのお礼など)と bot アカウントからのメンションは無視します。1日の実行回数(`runs_per_day`)と期間上限(`max_period_days`)は Web モードと共通です。

### Mistral Studio Free を使う場合

- 無料モードは既定で入出力が学習に使われる。使う前に Admin panel → Privacy の「Anonymous improvement data」をオフにする(Vibe 側のトグルとは別)
- Labs / Preview モデル(`labs-` で始まる ID)は opt-out しても学習対象になるので使わない
- 2026-11 時点の Free mode では `mistral-small` などの主要モデルは上限 0 RPM(429 code 1300、`x-ratelimit-limit-req-minute: 0`)で、pay-as-you-go が必要。Free で使えるのは Ministral 系(3b/8b/14b)で、各 2 RPM(モデルごとに別枠)。`open-mistral-nemo` も応答するが、現在 ministral-8b に転送され、枠も共有する(2026-12-06 実測)ので別枠としては数えない。例は日本語 TL 評価で最も良かった `ministral-14b-latest`
- 上限は組織ごとに違う。Admin panel → API → Limits の値に合わせて `rpm` / `tpm` を設定する。上限 0 のモデルを指定すると最初の 429 で 1日止まり、警告ログが出る
- API キーは `MISTRAL_API_KEY` 環境変数で渡す

開発者向けの約束は [AGENTS.md](AGENTS.md) にあります。

## ライセンス

[MIT](LICENSE)

このレポジトリはえーあいを使っています。 ![AI Slop](https://img.shields.io/badge/AI%20Slop-100%25-yellow)
