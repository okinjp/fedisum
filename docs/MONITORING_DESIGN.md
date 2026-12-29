# 監視の設計 (2026-12-29 起案、同日おきの決定を反映)

プロバイダ障害と daily の失敗を、人がログを読みに行かなくても
気づけるようにする仕組みの設計。実装はまだしていない。
おきの決定は第11節にまとめた。残っている未決は HTTP の
状態コードと、状態の口に心拍を含めるかの2点だけである。

## 1. 背景

2026-12-29 の朝、NanoGPT 側の提供条件が変わり、ng-ds と
ng-ds-reduce が全リクエストに 400 を返す状態になった。今朝の
daily 5件はすべて reducing で失敗し、おきがまとめの到着で
気づいて発覚した。手当てはモデル検証側で行い、redaily で
全件を再送して完了している。記録は model-eval ブランチの
evals/2026-12-29-nanogpt-zdr-pin.md にある。

教訓は2つある。

- プロバイダの失敗はリクエスト単位では INFO ログにしか
  残らず、障害が INFO の海に沈んだ。集約した信号が無い。
- 400 のような恒常エラーは長期停止の対象外のため、reduce の
  頭に居続けて失敗を繰り返した。止める仕組みが無ければ、
  頭のプロバイダの障害は全 run の障害になる。

おきの方向づけは次のとおり。

- 複数の daily が落ちるのは一時的な問題ではないはずで、
  webhook などでアラートを上げたい。
- webhook、Zabbix、Prometheus あたりでの監視対応を含めたい。
- WARN にする閾値は難しいが、何も出さないよりずっといい。

その後の決定で、監視の口は Zabbix 向けの状態の口と
Prometheus 向けのメトリクスの口の2つを持つ形になった。
恒常エラーの長期停止は今回の実装には含めない。第8節に
設計だけを残す。

## 2. 現状

実物で確認した今の形。

- GET /healthz は "ok" を返すだけの生死確認で、中身の状態は
  何も返さない。
- プロバイダの長期停止は internal/llm の verdict で決まる。
  429 はプロバイダごとの RateLimitParser が読み解き、401 と
  403 は1日停止、402 は1日停止、モデルの消滅は1日停止。
  それ以外のエラーは呼び出し単位でそのプロバイダを飛ばす
  だけで、停止には入らない。停止の状態は llm_state テーブル
  にプロバイダごとに保存され、再起動をまたいで保たれる。
- 1日停止に入るときだけ WARN ログが出る。レート制限の停止は
  INFO、通常の失敗はリクエスト単位の記録に留まる。
- run の終わりには run llm usage が INFO で1行出る。
  プロバイダごとの成功と失敗、入出力トークン、所要時間の
  集計で、数値としてはここに全部ある。ただし INFO のため
  障害時にも埋もれる。
- 管理コマンドの fedisum status には、閾値と終了コードの
  仕組みが既にある。判定は ok、warn、crit の3段で、終了
  コードは 0、1、2。work ループの心拍、bot の最終ポーリング、
  失敗 run 数、滞留 run を見る。ただしこれは DB を開いて
  実行するコマンドで、HTTP からは引けない。
- redaily の土台として、store にはその日に failed で終わった
  daily を数える FailedDailyRuns がある。
- 外側の見張りとして、フック fedisum-daily-failure-watch が
  稼働している。30分おきに redaily -dry-run の結果を確認し、
  失敗が2件以上あるときだけエージェントを起こして報告する。

## 3. 全体像

監視は4つの部品で構成する。

1. 状態の口: HTTP で引ける軽いステータス応答を JSON で
   返す。Zabbix の HTTP チェックが定期的に見に来る。
2. Prometheus の口: 同じ集計を Prometheus のテキスト形式で
   返す。Prometheus の scrape が定期的に取りに来る。
3. 出来事の口: 設定した webhook への POST。daily の最終
   失敗、プロバイダの長期停止入り、チェーン全滅の3種。
   配送は DB のキューを経由する。
4. ログの閾値: リクエスト単位の INFO とは別に、集約した
   WARN と ERROR を出す。

本体が死んだ場合は、本体の口からは当然何も出せない。
プロセスの死は状態の口が応答しないことで外側が検知し、
daily の失敗は外側の見張りが拾う。本体側の監視が入っても
フック fedisum-daily-failure-watch は残す。守備範囲が違い、
本体の口はプロバイダ障害のような中身の異常、外側は本体の
死と daily 失敗の二重化を担う。

出す情報の線引きは全ての口で共通にする。アカウント名、
利用者の識別子、プロバイダのエラー本文は出さない。出すのは
件数、プロバイダ名、停止の理由の分類、時刻だけにする。
プロバイダのエラー本文を記録しないのは現行の llm の方針と
同じで、応答本文にはリクエスト内容が反響しうるため。

## 4. 状態の口

### 4.1 形

GET /healthz とは別に、GET /statusz を新設する。応答は
JSON で、次の形を想定する。

```json
{
  "version": "v0.3.0",
  "now": "2026-12-29T02:00:00Z",
  "level": "warn",
  "daily": {
    "date": "2026-12-29",
    "done": 4,
    "failed": 1,
    "running": 0
  },
  "providers": [
    {
      "name": "ng-ds",
      "model": "deepseek-v4-flash",
      "state": "stopped",
      "reason": "http 400",
      "until": "2026-12-29T03:00:00Z",
      "last_success": "2026-12-29T01:12:33Z",
      "in_tokens": 182340,
      "out_tokens": 12980,
      "est_in_tokens": 190512,
      "usage_missing": 2
    }
  ],
  "providers_stopped": 1,
  "chain_down": false,
  "webhook_queue": {
    "pending": 0,
    "dead": 0
  }
}
```

- daily はサーバーローカルの当日の集計。done と failed と
  実行中・待ちの件数だけを出し、誰の分かは出さない。再送で
  回復した分は done に数える。
- providers はチェーン全員分。model は設定上のモデル名。
  state は ok か stopped、reason は停止の分類、until は
  停止の明け時刻、last_success はそのプロバイダが最後に
  成功した時刻。成功の記録が無いプロバイダでは
  last_success を省く。
- providers の in_tokens と out_tokens は当日のトークン
  合計で、応答の usage が報告した実測の累計。est_in_tokens
  は送信前の推定入力の累計で、usage_missing は usage を
  返さなかった成功応答の件数。数え方と由来の区別は
  第5.3節にまとめる。
- providers_stopped は停止中のプロバイダの件数。監視側が
  配列を数え直さなくて済むよう、集計も併せて出す。
- chain_down は第7.3節の定義で、全プロバイダが使えない
  状態かどうかを示す。
- webhook_queue は出来事の口の滞留で、pending は未配送の
  件数、dead は再送の上限に達して打ち切った件数。
- level は管理コマンドの status と同じ ok、warn、crit の
  3段に揃える。判定の材料は daily の失敗、プロバイダの
  停止、chain_down で、閾値は第7節と共有する。

応答を作る処理は DB の読み取りだけにし、プロバイダへの
問い合わせはしない。監視の口自体が負荷や障害の原因に
ならないようにするためで、管理コマンドの status が
DB だけを読む作りなのと揃える。work ループの心拍のような
プロセス内状態が要る項目は v1 では入れず、必要になったら
心拍を DB 経由にする拡張として別に考える。

### 4.2 認証

認証は案Aで決まった。設定に監視トークンを置いたときだけ
口を有効にし、リクエストは Authorization の Bearer で
トークンを比べる。一致しない場合は 404 を返し、未設定なら
/statusz 自体が無いものとして 404 を返す。トークンは
環境変数で渡し、設定ファイルには変数名だけを書く。既存の
秘密の扱いと同じ形になる。404 で返すのは存在自体を外へ
教えないためで、まとめページの他人と不存在を同じ 404 に
する現行の姿勢と揃う。

localhost 限定の案は、リバースプロキシの後ろでは接続元が
常にプロキシになるため採らない。HTTP の口を作らず管理
コマンドを監視側から定期実行する案は、本番に Zabbix 等から
jasmine へコマンド実行できる経路が無いため採らない。

### 4.3 Zabbix テンプレート

Zabbix 向けには、インポートできるテンプレートをこの設計と
一緒に置く。場所は monitoring/zabbix/fedisum-statusz.yaml
で、Zabbix 6.0 のエクスポート形式で書き、7.0 でもそのまま
読み込める形にする。

想定する運用はアクティブ監視である。fedisum と同じホストで
動く zabbix_agent 側、agent2 を含む、からサーバーへ結果を
送る構成にこのテンプレートを割り当て、取得先は既定で
そのホストの localhost の /statusz に向ける。HTTP エージェント
アイテムで /statusz を Bearer 認証つきで取得し、JSONPath の
依存アイテムで daily の失敗件数、停止中のプロバイダ件数、
chain_down、level を取り出す。トークンはテンプレートに
直書きせず、マクロ {$FEDISUM.STATUS_TOKEN} で渡す。シーク
レットテキスト型のマクロにしてある。

トリガーの開始値は次の3つを入れてある。

- daily の失敗が1件以上で high。
- chain_down が立ったら disaster。
- 停止中のプロバイダが30分続いたら average。

テンプレートには discovery も入れてある。providers
配列からプロバイダ名とモデル名を検出し、プロバイダ
ごとの入力トークンの実測合計と推定入力の累計を
アイテムプロトタイプで作る。数え方は第5.3節のとおりで、
実測と推定は別のアイテムに分ける。

### 4.4 HTTP の状態コード

level と HTTP の状態コードの関係は未決のまま残す。
選択肢は2つ。

- level が crit のときは 503、それ以外は 200 を返す。
  状態コードだけで拾う監視でも届く。
- 常に 200 を返し、判定は本文の level を読む側に任せる。
  本体の生死と中身の異常を混同しない。

同梱の Zabbix テンプレートは、どちらの形になっても本文を
読めるよう、受け付ける状態コードに 200 と 503 の両方を
入れてある。

## 5. Prometheus の口

### 5.1 形

GET /metrics を新設し、Prometheus のテキスト形式で返す。
中身は状態の口と同じ集計で、集計の処理自体は1つにまとめ、
形式だけを2つに分ける。Zabbix は /statusz の JSON を読み、
Prometheus は /metrics を scrape する、という役割分担に
する。

認証は状態の口と同じ案Aで、同じ監視トークンを使う。
Prometheus の scrape 設定は Bearer トークンを送れるため、
口ごとに認証の仕組みを分ける必要はない。未設定なら
/metrics も 404 を返す。

### 5.2 メトリクス

| メトリクス | 型 | ラベル | 意味 |
| --- | --- | --- | --- |
| fedisum_daily_runs | gauge | result | 当日の daily の件数。result は done、failed、running |
| fedisum_providers_stopped | gauge | なし | 停止中のプロバイダの件数 |
| fedisum_provider_stopped | gauge | provider | そのプロバイダが停止中なら 1、そうでなければ 0 |
| fedisum_provider_stop_until_timestamp_seconds | gauge | provider | 停止の明け時刻。停止していないときは 0 |
| fedisum_provider_last_success_timestamp_seconds | gauge | provider | 最後に成功した時刻。記録が無いプロバイダでは出さない |
| fedisum_provider_input_tokens_total | counter | provider、model | 当日分の入力トークン合計。応答の usage が報告した実測のみを積む |
| fedisum_provider_output_tokens_total | counter | provider、model | 当日分の出力トークン合計。実測のみ。推論トークンは内訳を取らないため込みになる |
| fedisum_provider_estimated_input_tokens_total | counter | provider、model | 送信前の推定入力の当日分合計。失敗した試行も含む |
| fedisum_provider_usage_missing_total | counter | provider、model | usage を返さなかった成功応答の当日分件数。実測のカバー率を見るためのもの |
| fedisum_chain_down | gauge | なし | チェーン全滅なら 1、そうでなければ 0 |
| fedisum_level | gauge | なし | 状態の口の level を数値にしたもの。ok は 0、warn は 1、crit は 2 |
| fedisum_webhook_queue_pending | gauge | なし | webhook キューの未配送の件数 |
| fedisum_webhook_queue_dead | gauge | なし | webhook キューで打ち切った件数 |
| fedisum_webhook_queue_oldest_pending_timestamp_seconds | gauge | なし | 最も古い未配送イベントの投入時刻。キューが空なら出さない |

出力の例。

```text
# HELP fedisum_daily_runs Daily summaries today, by result.
# TYPE fedisum_daily_runs gauge
fedisum_daily_runs{result="done"} 4
fedisum_daily_runs{result="failed"} 1
fedisum_daily_runs{result="running"} 0
# HELP fedisum_provider_stopped Whether the provider is stopped (1) or not (0).
# TYPE fedisum_provider_stopped gauge
fedisum_provider_stopped{provider="ng-ds"} 1
fedisum_provider_stopped{provider="syn-ds"} 0
# HELP fedisum_chain_down Whether every provider in the chain is unusable (1) or not (0).
# TYPE fedisum_chain_down gauge
fedisum_chain_down 0
```

状態の口と同じく、応答は DB の読み取りだけで作る。
プロバイダ名はラベルに出るが、これは第3節の線引きの
範囲内で、アカウント名や利用者の識別子は出さない。

### 5.3 トークンの集計

投入トークンは、推定と実測の両方が既存の仕組みで既に
取れている。設計の仕事は、その2つを混ぜずに永続化して
口に出すことになる。

実物で確認した取得の経路は次のとおり。

- 推定は送信前に常に行われている。norm.EstimateTokens
  が本文から入力トークンを見積もり、リクエストの
  EstInputTokens としてプロバイダの入力予算の判定と
  チャンク分割に使われている。見積もりは ASCII を
  4字で1トークン、非 ASCII を1字1トークンとする粗い
  式で、実測と一致するものではない。
- 実測は応答の usage から取れている。送信処理が
  prompt_tokens と completion_tokens を読み、応答の
  InTok と OutTok に入れている。Engine の run 集計は
  プロバイダごとに入力と出力の合計を既に積んでおり、
  run llm usage のログ行はその集計を出している。永続
  カウンタへの加算は、この集計と同じ場所に差し込める。

カウンタの持ち方は次のとおりにする。

- エラー率の材料と同じプロバイダ別カウンタに、入力
  トークンと出力トークンの合計を持たせる。加算する
  のは usage が報告した実測だけで、推定は混ぜない。
- 推定は別の列 est_in_tokens に分ける。こちらは送信
  前に分かるため、失敗した試行の分も積める。実測の
  列と推定の列は由来が違うので、合計したり差し引いた
  りする対象にはしない。
- usage を返さないプロバイダでは実測が 0 になり、
  本当に 0 の入力と区別がつかない。そのため、usage
  を返さなかった成功応答の件数を usage_missing と
  して別に数え、カウンタと口の両方に出す。実測の
  合計がどこまで信用できるかは、この件数と成功件数
  の比で判断する。
- 推論トークンの内訳は取っていない。多くの互換 API
  では completion_tokens に推論分が含まれるため、
  out_tokens は推論込みの値になる。内訳が要るように
  なったら、応答の内訳フィールドの解析を別に足す。
- 状態の口では providers の各要素に in_tokens、
  out_tokens、est_in_tokens、usage_missing を当日の
  合計として出す。Prometheus の口では第5.2節の
  カウンタとして、provider と model のラベル付きで
  出す。Zabbix 側は第4.3節の discovery が拾う
  プロバイダごとに、入力トークンのアイテムを
  プロトタイプで作る。

## 6. 出来事の口

### 6.1 イベント

webhook へ POST するイベントは3種。

- daily_failed: daily の run が最終失敗したとき。run の
  終了処理が失敗で確定した時点で1回だけ積む。再送で積んだ
  run の失敗も同じイベントで積む。再送は種別 redaily と
  して記録されるので、本文で区別できる。
- provider_stopped: プロバイダが長期停止に入ったとき。
  既存の verdict による1日停止とレート制限の停止が対象。
  停止のたびではなく、停止に入る遷移で1回だけ積む。
- chain_down: チェーン全滅に入ったとき。第7.3節の定義で
  判定し、入る遷移で1回だけ積む。復旧のイベントは v1
  では送らない。復旧は状態の口と Prometheus の口で見える。

本文は JSON で、イベント種別、発生時刻、対象のプロバイダ名
や件数だけを持つ。daily_failed でもアカウント名は出さない。

```json
{
  "event": "daily_failed",
  "at": "2026-12-29T02:03:11Z",
  "detail": {
    "target": "both",
    "remedy": false
  }
}
```

### 6.2 キューと配送ワーカー

配送は DB のキューを経由する形で決まった。経路障害や
受け手側の停止があっても、回復後に再送できるようにする
ためである。プロセス内だけの再試行では、再起動や長時間の
経路障害でイベントが失われる。

キューは新しいテーブル webhook_queue に置く。テーブルを
足すため、スキーマの版を7へ上げる。スキーマの版番号は
PHP 版と共有する約束なので、PHP 側にも同じ版7で同じ表を
入れる。

| 列 | 意味 |
| --- | --- |
| id | 行の識別子 |
| event | イベント種別。daily_failed、provider_stopped、chain_down |
| payload | 送る JSON 本文そのもの |
| created_ms | 投入した時刻 |
| attempts | 配送を試した回数 |
| next_attempt_ms | 次に配送を試す時刻 |
| state | pending、sending、done、dead のいずれか |
| last_error | 最後の配送失敗の分類。状態コードと種別だけで、応答本文は入れない |
| delivered_ms | 配送できた時刻。未配送では空 |

配送の約束は次のとおり。

- イベントの発生点では行を1つ INSERT するだけにする。
  run の処理はキューの投入で待たせない。
- 配送ワーカーは serve の work ループに相乗りし、10秒
  間隔で next_attempt_ms の来た行を取る。行を sending に
  してから送り、成否で状態を更新する。プロセスが途中で
  死んだら sending のまま残るため、一定時間を超えた
  sending は pending に戻す。
- POST は netguard を通し、タイムアウトは5秒。監視の口が
  SSRF の抜け道にならないようにするためで、非公開アドレス
  への送信は allow_private_hosts の設定に従う。LAN 内の
  Zabbix や Prometheus の受け手へ送る構成では、その設定が
  要る場合がある。
- 認証は Authorization の Bearer ヘッダ1つまでを想定する。
  値は環境変数から取る。署名はしない。URL は設定キーで
  渡し、URL 自体に秘密を埋め込まない運用を README に書く。
- 成功したら done にして delivered_ms を記録する。失敗
  したら attempts を増やし、next_attempt_ms を指数
  バックオフで先へ送る。間隔は1分から始め、倍々に延ばして
  上限は6時間にする。
- 試行回数が monitor.webhook_max_attempts、既定は10回、
  に達したら dead にして WARN ログを1行出す。dead の行は
  消さずに残し、状態の口と Prometheus の口の件数で見える
  形にする。
- done と dead の行は保持期間を30日とし、既存の保持期間の
  掃除に相乗りして消す。
- 配送の順序は投入順を基本とするが、再送が混ざるため
  厳密な順序は保証しない。受け手は本文の発生時刻で判断
  できる形にしてある。

## 7. ログの閾値

### 7.1 プロバイダ失敗の集約 WARN

プロバイダごとに、失敗の時刻をプロセス内で持つ。窓の間に
閾値へ達したら WARN を1回出し、窓が過ぎるまでは同じ
プロバイダについて繰り返さない。開始値は次のとおりで
決まった。いずれも設定値にして運用で調整できるようにする。

- 窓は10分、閾値は5回。

数える失敗は、プロバイダへ向けたリクエストの失敗全般と
する。429 や verdict のある停止は既に別の記録があるため
数えない。ネットワーク到達不能、接続失敗やタイムアウトや
名前解決の失敗、も失敗に数えることにした。理由は2つある。
到達不能そのものが、エンドポイントの消滅や経路の障害と
いう気づきたい出来事であること。そして到達不能を除くと、
相手が応答しない形の障害では集約 WARN が一切出なくなる
こと。こちらの回線側の障害では全プロバイダが WARN に
なりうるが、窓で集約されるため1窓にプロバイダあたり
1回で収まり、それ自体が回線障害の信号として読める。

プロセス内の集計で足りる理由は、serve と cron work の
2プロセス構成でも、LLM を実際に叩くのは主経路の側で
一貫しているため。ただし再起動で集計は消える。再起動の
直後に障害が続く場合は、次の窓で改めて WARN が出るので
実害は小さい。

### 7.2 run を通して成功ゼロのプロバイダ

run llm usage の集計で、リクエストを送ったのに成功が
0回だったプロバイダがあれば、run の終わりに WARN を
1行出す。INFO の集計行は現行どおり残し、WARN はその
要約として別に出す。集計行を読まなくても、使ったのに
全滅したプロバイダがいたことだけは WARN で分かる形に
なる。リクエストを送らなかったプロバイダは対象外で、
控えの門で待っていただけのプロバイダを WARN にしない。

### 7.3 daily の最終失敗とチェーン全滅

- daily の run が最終失敗したら ERROR を1行出す。手動の
  run の失敗は対象にしない。daily は最低保証という位置
  づけで、失敗は運用者の手当てが要る出来事だから。
- チェーン全滅の判定は、run の終わりと状態の口で分ける
  形で決まった。run の終わりでは、その run で全プロバイダ
  が停止中か失敗し、成功が1つも無い状態を全滅とする。
  ERROR を出し、webhook の chain_down も同じ判定で積む。
  状態の口と Prometheus の口では、応答時点ですべての
  プロバイダが停止中のときに chain_down を立てる。run の
  文脈が無い場所では停止状態だけが材料になるためで、
  2つの判定が食い違う場面がありうることはここに明記して
  おく。

## 8. 恒常エラーの長期停止は今回は入れない

おきの決定で、恒常エラーの長期停止は今回の実装には
含めない。将来有効化できるよう、設定キーのフラグと
開始値の案だけを設計に残す。実装の切り分けでも今回の
範囲外に置く。

### 8.1 将来の案

verdict の無い 4xx のうち、429、401、403、402 とモデル
消滅に当たらないものについて、同一プロバイダで同じ
ステータスコードの失敗が連続したら、一定時間の停止に
入れる。開始値の案は次のとおり。

- 連続10回で、1時間の停止。
- 成功が1回あれば連続の数えは 0 に戻る。
- 停止に入るときは WARN を出し、webhook の
  provider_stopped を送る。停止の状態は既存の llm_state
  に理由の分類つきで保存し、管理コマンドの llm と状態の
  口で見える形にする。
- 連続回数と停止時間はプロバイダごとの設定ではなく
  全体の設定値にする。プロバイダごとに変えたくなったら
  その時点で足す。

### 8.2 リスクと手当て

400 はリクエスト固有の入力でも返るため、健全なプロバイダを
入力のせいで止める恐れがある。手当ては3つ。

- 同じステータスコードの連続だけを数える。400 と 404 が
  混ざる場合は数えない。
- 閾値を高めに置き、停止は1時間と短くする。止めすぎても
  1時間で戻り、その間に他のプロバイダが担う。
- 数えるのはプロバイダが応答した HTTP の失敗だけにする。
  タイムアウトや接続失敗は数えない。相手の状態ではなく
  こちらの回線や入力の問題である可能性が高いため。第7.1節
  の WARN の集計が到達不能も数えるのとは条件が違う。
  WARN は知らせるだけだが、停止は相手を外す行為だから
  である。

それでも、入力が原因の 400 が10回続く run では健全な
プロバイダが1時間止まる。この影響を受け入れるかどうかが、
将来有効化するときの判断になる。

## 9. 設定キー

監視の設定は monitor の節にまとめる。未知キーの検出は
既存の仕組みで効く。

| キー | 意味 | 既定 |
| --- | --- | --- |
| monitor.status_token_env | 状態の口と Prometheus の口のトークンを読む環境変数名。空なら両方の口を無効にする | 空 |
| monitor.webhook_url | 出来事の口の送信先 URL。空なら送らない | 空 |
| monitor.webhook_auth_env | webhook の Bearer トークンを読む環境変数名 | 空 |
| monitor.webhook_max_attempts | webhook の配送を打ち切る試行回数 | 10 |
| monitor.warn_window_sec | 失敗集約の窓の秒数 | 600 |
| monitor.warn_failures | 窓の中で WARN にする失敗回数 | 5 |
| monitor.persistent_stop_enabled | 恒常エラーの長期停止を有効にするフラグ。今回は未実装で、将来の実装で使う | false |
| monitor.persistent_stop_after | 恒常エラーで停止に入る連続回数。将来用 | 10 |
| monitor.persistent_stop_sec | 恒常エラーの停止秒数。将来用 | 3600 |

fedisum check の実効設定表示に monitor の節を足し、
トークンや URL の値は表示しない。webhook URL は
ホスト名までなら表示してよいが、経路に秘密を含む
場合があるため、既定では表示しない側に倒す。

## 10. 実装の切り分け

決まった項目から、次の順で実装できる形にしておく。

1. ログの閾値: 第7節。変更範囲は llm の集計と pipeline の
   run 終了処理で、設定キーの追加を伴う。
2. 状態の口と Prometheus の口: 第4節と第5節。web への
   ルート追加と、store の集計読み取り。集計は1つの処理に
   まとめ、JSON とテキストの2形式で出す。FailedDailyRuns
   と llm_state の既存の読み取りを土台にできる。トークン
   合計は、プロバイダ別カウンタへ Engine の run 集計と
   同じ場所で加算する分をこの段階に含める。Zabbix
   テンプレートはこの段階で実物に合わせて直す。
3. 出来事の口: 第6節。スキーマ版7で webhook_queue を足し、
   イベントの発生点では行を積むだけにし、配送ワーカーを
   work ループに足す。イベントの発生点は 1 と 2 の判定と
   同居させる。

恒常エラーの長期停止は今回の範囲外で、上の段階には含め
ない。llm の verdict と llm_state の形に触るため、やると
なったら単独の変更にする。

各段階で、閾値や停止のような守りのテストは、守りを外すと
落ちることを確かめる。実プロバイダへの確認は行わず、
偽サーバーとテストデータで確かめる。

## 11. 決めること

### 11.1 決まったこと

2026-12-29 のおきの決定。

- D1: 状態の口の認証は案Aのトークン方式にする。
  Prometheus の口も同じトークンで認証する。
- D4: webhook の配送は最初から DB キューにする。経路
  障害などで再送する可能性があるため。
- D5: webhook の認証は Bearer ヘッダ1つまでを想定する。
  署名はしない。
- D6: WARN の開始値は窓10分で5回を採用する。ネット
  ワーク到達不能も失敗に数える。第7.1節に理由を書いた。
- D7: 恒常エラーの長期停止は今回の実装に入れない。
  設定キーにフラグだけを残す。
- D8: チェーン全滅の判定は、run の終わりの判定と状態の
  口の判定で分ける推奨形で確定する。

あわせて、監視対応の対象として Prometheus の口を付ける
ことと、zabbix_agent のアクティブ監視側のテンプレートを
付けることも決まった。

### 11.2 残っている未決

- D2: 状態の口の HTTP コードを、crit で 503 にするか、
  常に 200 で level は本文に任せるか。
- D3: 状態の口に work ループの心拍や bot の最終ポーリングを
  含めるか。含める場合は心拍を DB 経由にする追加の実装が
  要る。v1 は daily とプロバイダだけに絞るのが推奨のまま
  残す。
