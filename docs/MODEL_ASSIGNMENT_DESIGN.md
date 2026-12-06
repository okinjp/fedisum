# 取得段階の抽象化+キャッシュと、Mistral / Groq のモデル割り振り

2026-12-06、おきの「取得段階もキャッシュ搭載で抽象化したほうが
いいから、Mistral と Groq で具体的なモデルを振りながら検討したい」
を受けて、`LLM_PARALLEL_DESIGN.md`（並行化の軸と段階分け）の続きとして
検討した記録。土台は main（`ffeff3b`）。設計までで、実装コードは
変更していない。`workers` / `map_parallel` / `max_concurrency` は
前メモで提案した未実装の設定キーで、本メモの JSON 例はその前提。

結論を先に書く。

- **取得の抽象化は、Reader の decorator 一枚に全部を載せない。**
  同時実行・レート・singleflight を担う「取得ゲート」は Reader の
  decorator として被せる。一方、本文キャッシュは Home / Mentions の
  ページ取得を透過的に置き換える形にはせず、pipeline 側の
  「選ばれたノートの本文を引く」層に置く。素材の選び方
  （HTL 取得 + screening）を毎回やるという本文キャッシュ方針の
  不変条件は、この分け方で守る。
- **モデル割り振りは、品質と1日の捌きでは Mistral 中心、
  速さと枠の読みやすさでは Groq 中心、ただし Groq は TPM と
  TPD が実質の上限**で、30 RPM という数字ほどは速くも多くもない。
  推奨は混合案（map は Mistral の大きな入力枠、reduce は
  Mistral 14b 主・Groq 120b 控え）だが、それには
  「控えプロバイダがチャンク／reduce の大きさを決めない」という
  サイズ決定の見直しが前提になる。
- **2026-12-06 改訂（おきの決定）**: Mistral と Groq の無料枠は
  他の用途と共有せず、**fedisum 専用として全量使える**前提に
  置き換えた。枠を温存する理由が消えたので、控え判定の
  しきい値は原則撤廃して無条件並行投入にし、Groq の3モデル
  全て（120b 含む）を map にも参加させる。評価も専用枠の中で
  行う。推奨構成は混合案のまま、ただし「控え」ではなく
  「全モデル常時参加」の形に変わる（2 節）。

## 0. 前提と見積もりの物差し

### 0.1 標準 run の置き方

以下の見積もりは、比較のための物差しとして次の標準 run を置く。
実測値ではない。

- screening を通ったノート 1,000 件、LLM 入力行
  （`[番号] @author R12 | 本文`）の平均 70 トークン相当
  （`EstimateTokens` の保守的見積もりで、本文は200字上限）。
  本文コーパスは約70,000トークン。
- プロンプト等の固定分 `promptOverhead` は 900 トークン／リクエスト。
- map 出力は実測換算で1ノート約13トークン＋固定分
  （`AutoChunkNotes` の根拠）。reduce 入力は map の話題 JSON で、
  標準 run では約8,000〜11,000トークン、出力約1,500トークンと置く。
- 応答時間は Mistral 20秒、Groq 10秒と置く（推測。Groq は
  LPU で速いとされるが、reasoning の有無で変わる）。

チャンク数は現行仕様で決まる。入力予算は map 担当プロバイダの
最小 `InputBudget`（`max_input_tokens` と、TPM がある場合は
`tpm − max_output_tokens` の小さい方）から固定分900を引いたもの、
1チャンクのノート数は `AutoChunkNotes`（最小の
`max_output_tokens` から決まる）と入力予算の両方で縛られる。

| map 担当 | 入力予算（本文分） | ノート数上限 | 実効ノート数 | チャンク数 | map 入力合計 |
|---|---|---|---|---|---|
| Mistral（入力12,000 / 出力3,000） | 11,100 | 168 | 約158（入力律速） | 7 | 約76,300 |
| Groq（入力5,500 / 出力1,500、TPM 8,000） | 4,600 | 75 | 約65（入力律速） | 16 | 約84,400 |

Groq を map に入れると、チャンクが小さくなって件数が約2.3倍になり、
固定分900×件数だけ入力も増える。**チェーンに1つでも小さい
プロバイダを混ぜると、全体のチャンクがその大きさに揃う**のが
現行仕様で、割り振り検討の中心論点になる（2.5 節）。

1 run のトークン総量は、入力＋実際の出力でおよそ:

- Mistral 構成: map 入力76,300 + map 出力約10,500 +
  reduce 入力約9,900 + reduce 出力約1,500 ≒ **98,000トークン**
- Groq 構成: map 入力84,400 + map 出力約16,000 +
  reduce 入力約9,900 + reduce 出力約1,500 ≒ **112,000トークン**
  （reasoning トークンは含まない。含まれればその分増える）

### 0.2 候補モデルと制限

Mistral は repo の実測を優先する（README「Mistral Studio Free を
使う場合」、2026-11 時点）。

| モデル | 制限（実測） | 備考 |
|---|---|---|
| `ministral-14b-latest` | 2 RPM | 日本語 TL 評価で最良（実測） |
| `ministral-8b-latest` | 2 RPM | |
| `open-mistral-nemo` | 2 RPM | モデル一覧に無くても応答する（2026-12-05 実測） |
| `ministral-3b-latest` | 2 RPM（Ministral 系として） | 候補。品質未実測（2.1 節） |
| `mistral-small` 等の主要モデル | 上限 0 RPM（429 code 1300） | Free では使えない |

TPM・日次／月次トークン上限は repo に実測が無い。429 の解釈には
`x-ratelimit-remaining-tokens-month`（月の枠）が実装されているので
月次枠は存在するが、量は組織ごとに違う。Web 上の情報は
「Free mode は API アクセスを含まない」「1 RPS / 500K TPM」
「月10ドル分のクレジット」など互いに食い違い、実測
（Ministral 系と nemo が各2 RPM で実際に使えている）とも合わない。
**Mistral の上限は Admin panel の実値でしか決まらない**ものとして扱い、
本メモでは RPM だけを根拠にし、日次容量は式の形で示す。

Groq Free はモデルごとに同じ枠（公開情報、2026-11-25 時点。
Groq の rate limits ページを引いた複数の二次情報で一致。
正確な値は組織の Limits ページが正）。

| モデル | RPM | RPD | TPM | TPD | 備考 |
|---|---|---|---|---|---|
| `openai/gpt-oss-120b` | 30 | 1,000 | 8,000 | 200,000 | reasoning、JSON mode / structured outputs 対応 |
| `openai/gpt-oss-20b` | 30 | 1,000 | 8,000 | 200,000 | reasoning（low/medium/high、既定 medium） |
| `qwen/qwen3.8-27b` | 30 | 1,000 | 8,000 | 200,000 | preview。reasoning は既定 none、low/medium/high 可 |

前提（2026-12-06 決定）: 上の Mistral 3モデル（+3b 候補）と
Groq 3モデルの無料枠は、他の用途と共有しない fedisum 専用枠として
全量使える。したがって「枠を温存する」「評価枠を別に用意する」
といった配慮は不要で、残る制約は枠そのものの大きさと、
品質・完成順序のための割り振りだけになる。ただし Mistral の
月次枠の量は専用前提でも不明なままである（下記）。

TPM が律速になる計算が要点。fedisum のペーシングは
「推定入力 + `max_output_tokens`」を1リクエストのトークン数として
`60 × トークン数 / TPM` 秒の開始間隔を空ける。Groq の標準形
（入力5,500 + 出力1,500 = 7,000）では間隔は約52.5秒で、
**実効は約1.1件/分**。30 RPM は到達しない。チャンクを小さくしても
総トークンが同じなら所要時間はほぼ変わらない
（23チャンク×4,900トークンでも3モデル並行で約4分半）。
Groq の速さは応答時間の短さであって、枠の太さではない。

## 1. 取得段階の抽象化とキャッシュ

### 1.1 現行の取得まわり

- active は本人のトークンで `notes/timeline` と `notes/mentions` を
  100件ずつ、cursor を辿って直列に読む。ページ間隔 `PageDelay`
  （既定1秒）は run の `next_ms` で表現され、sleep はしない。
- passive は bot トークンで `users/following` を読み、フォロー先ごとに
  `users/notes` を1ページずつ読む。フォロー先の進捗
  （cursor / frontier）は DB にあり、k-way merge の打ち切り判定が
  入っている。`MaxPassive`（既定2）が取得段階の同時 run 数を絞る。
- screening の著者確認は `author_cache`（ホスト+ユーザーID →
  #nobot かどうか、TTL 既定24時間）が既にあり、欠けた分だけ
  `users/show` を100件ずつ引く。passive のフォロー一覧取得時に
  著者キャッシュを温める形も入っている。
- ミュート／ブロック等は `accounts.filters_json` に暗号化して保存され、
  Web 表示側は10分 TTL で取り直す。アカウント単位の私的情報。
- 未push3コミットで `internal/fedi` の Reader 抽象
  （Me / Home / Mentions / Authors、読み取り専用）と
  mkreader / mdreader が入る予定。passive は bot クライアントを
  そのまま使う形で、Reader の外にある。差分は手元に無いので、
  本メモはこの Reader を土台にする前提で書き、再実装はしない。

取得の律速は現行では「ページ数 × (PageDelay + 応答時間)」で、
1,000件なら10ページで約10〜20秒。LLM 側（数分）に比べれば小さいが、
passive はフォロー先500人×1ページ目だけで500回の API 呼び出しになり、
PageDelay 1秒なら約8分超と、LLM より長くなり得る。
キャッシュと並行化が効くのは主に passive と、同じノートを
複数 run が読む重なりである。

### 1.2 層の分け方（推奨形）

Reader の decorator に全部を載せると、本文キャッシュが
「ページ取得の透過的な置き換え」になり、素材の選び方が
キャッシュに引きずられる。本文キャッシュ方針
（`BODY_CACHE_POLICY.md`）の不変条件は
「素材に入るかどうかは毎回 HTL 取得 + screening で決め、
キャッシュは選ばれたノート ID に対して本文を引くだけ。
列挙経路は作らない」なので、層を2つに分ける。

**(a) 取得ゲート（Reader decorator）** — 同時実行・レート・
singleflight だけを担い、結果は変えない。

```go
// 形の案。Reader は未push側の定義に合わせる
type Gate struct {
    inner  fedi.Reader
    key    GateKey // host + api + 資格情報の同一性（account ID / bot）
    sem    chan struct{}
    pace   *pacer // ホスト単位の開始間隔
    flight *singleflight.Group // 同一リクエストの合流
}
```

- 資格情報の同一性はトークンそのものではなく account ID / bot の
  区別で持つ。同じホストでも本人のトークンと bot トークンは
  別枠、同じアカウントの複数 run は同枠、が原則。
- Home / Mentions のページ取得は、同一キー・同一 cursor の
  同時リクエストだけ singleflight で合流させる（結果の共有は
  同一アカウント内のみ。キャッシュとしては保持しない）。
- Authors は (b) の著者キャッシュと接続する。

**(b) 本文・著者キャッシュ（pipeline 側）** — screening の前後で
pipeline が明示的に引く。

- 取得したページからは、まずメタ情報（ID、著者、可視性、CW 有無、
  返信先、反応数など screening と表示に要るもの）と本文を分ける。
  現行 `NormNote` はこの両方を1つに持つので、分割は
  `NoteMeta` + `BodyRef` のような形になる。
- screening はメタ情報と著者情報（#nobot）だけで判定できる部分
  （可視性、bot、#nobot、低信号の一部）を毎回行う。本文が要るのは
  低信号判定（3字以下）とスレッド結合と map 入力の組み立てで、
  ここで初めて本文キャッシュを引く。引けなければ取得済みページの
  本文を使い、公開・ホームのものだけ書き込む。
- つまりキャッシュヒットで減るのは「正規化と保存の重複」と
  「passive で同じノートを何度も材料化するコスト」であって、
  タイムラインのページ取得そのものは減らない
  （API が本文込みで返す以上、ページは毎回取る）。
  ここを誤解すると効果見積もりを外す。ページ取得を減らせるのは
  passive のフォロー先ごとの `users/notes` で、既知ノート率が
  高いフォロー先の打ち切りを早める、といった間接的な形だけである。

不変条件の守り方:

- キャッシュのキーは `(取得元ホスト, ノートID)`。利用者ごとに
  違う本文を返す実装があり得るかは方針メモの別枠調査のまま残し、
  キーにホストを含めることで少なくともサーバー間の汚染は断つ。
- 書き込みは公開・ホームのみ、持つのは正規化テキストと CW 見出し
  だけ。`NormNote.Raw`（ミュートワード照合用の生テキスト）は
  持たない。フォロワー限定・ダイレクトは書き込み時点で切る。
- 読み出しは「screening を通った ID に対して」だけ。
  キャッシュを列挙する API を作らず、テストで縛る
  （方針メモの要求通り）。
- 編集・削除は方針メモ通り、HTL 側で拾えた範囲で捨てる。
  Misskey の Note には更新時刻が無い（現行クライアントの型にも
  無い）ので、編集検知は「再取得したページの本文が違う」場合の
  上書きに限る。Mastodon 側は `edited_at` が使えるはずだが
  未push差分が届いてから確認する。

### 1.3 キャッシュ対象の棚卸しと線引き

| 対象 | 持つか | 形と TTL | 理由 |
|---|---|---|---|
| ノート本文（公開・ホーム） | 持つ | 正規化テキスト+CW見出し、TTL24時間スライド・上限7日、バックアップ除外 | 方針メモ決定済み |
| ノート本文（フォロワー限定・DM） | 持たない | — | 方針メモ。run 内の保存のみ |
| 著者 #nobot / bot 判定 | 持つ（既存） | `author_cache`、TTL24時間。プロフィール文そのものは持たない | 既存の形を維持。削除済みユーザーの負キャッシュも現行通り |
| 著者プロフィール文 | 持たない | — | #nobot 判定結果だけあれば足りる |
| ミュート／ブロック／ワード | 持つ（既存） | アカウント単位・暗号化・TTL10分。共有しない | 私的情報。singleflight は同一アカウント内のみ |
| フォロー一覧 | 原則持たない | 持つなら依頼者+bot 単位で短 TTL、かつ `followingVisibility` の確認は毎回 fresh | 非公開設定の尊重（passive 可視性の決定）と衝突しやすい。設定変更後に古い一覧で作る事故を避ける |
| タイムラインのページ | 持たない | 同一アカウント・同一 cursor の in-flight 合流のみ | 可視性とミュートがアカウントごとに違い、素材選択そのもの。保持すると不変条件を破る |
| メンションのページ | 持たない | 同上 | 同上 |
| フォロー先のノートページ（passive） | ページとしては持たない | 本文キャッシュ経由の材料化省略のみ | ページの鮮度がカバー率の意味を決める |
| Me（言語設定等） | 持たない | run 開始時に1回 | 安く、鮮度が要る |

### 1.4 並行取得の上限の持ち方

上限は3つの粒度で持つ。

1. **ホストごと**: 同一サーバーへの同時接続数と開始間隔。
   相手サーバーの負荷と 429 回避が目的。既定は同時2〜4、
   開始間隔は現行 `PageDelay` の置き換えとして
   ホスト単位ペーシングに寄せる（run 単位の `next_ms` 遅延は
   「その run の次ページは1秒後」であって全体レートではない）。
2. **資格情報ごと**: 同一トークンの同時実行。Misskey のレートは
   トークン／アカウント単位の面があるので、bot トークンは全体で
   1枠を共有する。`MaxPassive` は「passive run の同時数」という
   粗い上限で、取得ゲートが入れば bot 枠の上限に置き換えられるが、
   run 数としての上限（カバー率計算や DM の集中を避ける）は
   別に残す価値がある。併存させ、意味を分けて文書化する。
3. **全体**: ワーカー数×取得並行度が DB（SQLite 1接続）と
   メモリ（`included()` 全件読み込み）に与える上限。

singleflight は2箇所。同一ページの同時取得（同一アカウント）と、
同一著者の同時 `users/show`（author_cache の stampede 対策。
現行は screening が直列なので起きないが、並行化で起きる）。
本文キャッシュへの同時書き込みは upsert で冪等にし、
読み出しの合流は不要（DB 読みが安い）。

passive のフォロー先並行は、k-way merge の打ち切り判定
（frontier が MaxNotes 番目の時刻以下なら止める）と相性が悪い。
並行に読むと「読まなくてよかったページ」を先読みする分だけ
API 呼び出しが増える。形としては、フォロー先を frontier の
新しい順に並べた優先度付きキューとして、同時 N 人まで読む。
打ち切り判定は「未読フォロー先の frontier 最大値」で行い、
先読みの無駄は N に比例する。N=2〜4 なら無駄は小さく、
500人×1秒の直列約8分が数分に縮む。

### 1.5 段階キューか、run ステップ方式のままか

| 形 | 利点 | 欠点 |
|---|---|---|
| 現行 run ステップ方式 + ワーカープール（前メモ第1段階） | リース・進捗・再開の仕組みが既にある。段階ごとの上限は claim 条件で表現できる | 段階ごとの滞留が見えにくい。取得が速くなると LLM 待ち run が増え、リースと DB 行が滞留する |
| 段階キュー分離（fetch / screen / chunk / map / reduce を別ワーカー群） | 段階ごとに並行度と上限を独立に決められる。律速の可視化が容易 | 状態機械が二重になる（run 状態とキューの両方）。PHP ポートの粒度と合わない。実装大 |

推奨は前者。キャッシュで取得が速くなると律速は LLM 側へ移り、
問題は「取得ワーカーを増やす」ことではなく
「LLM 待ちの run をどう並べるか」（前メモの優先順位と
控え判定）になる。段階キューは、取得と LLM の並行度を
独立に運用したくなった時点で、claim 条件の拡張として
段階的に寄せれば足りる。

## 2. Mistral と Groq のモデル割り振り（専用枠前提）

専用前提で変わるのは主に3点。控え判定のしきい値
（`use_when_wait_over_sec`）は原則撤廃して全モデル無条件並行、
Groq 120b も map に参加、評価は専用枠の中で行う。
枠を温存する理由が消えた分、割り振りの目的は
「品質の良いモデルを優先しつつ、完成が遅れない順序で
全枠を使い切る」ことに絞られる。

並行数の推奨値（専用前提）:

- `workers: 3`（run 間の並行。取得段階の上限と DB が先に効く）
- `map_parallel: 6`（1 run の map ファンアウト上限。
  プロバイダ枠の合計が実質の上限で、複数 run では
  チャンク単位の公平配分が要る。前メモの優先順位の話）
- `max_concurrency`: Mistral は各2（開始間隔30秒に対し
  応答が30秒を超えると1では RPM 枠を余らせるため）、
  Groq は各1（TPM ペーシング約52秒に対し応答約10秒で足りる。
  小さいチャンクを多用するなら2）

### 2.1 構成案A: Mistral 中心（専用版）

14b / 8b / nemo を全て map に無条件参加させ、reduce は
14b 優先（完成順序のため、reduce 待ちが近い run の map に
14b を使い切らない配分が要る。2.8 節）。
`ministral-3b-latest` は4つ目の開始枠（合計8開始/分）として
候補に入れるが、3b の日本語要約と JSON 安定性は未実測で、
品質を落としてまで枠を増やす価値があるかは評価次第。
入れるなら map 専用・優先度最下位で、評価で不合格なら外す。

```json
{
  "workers": 3,
  "map_parallel": 6,
  "providers": [
    {"name": "mistral-14b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-14b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 2,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},
    {"name": "mistral-8b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-8b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 2,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"]},
    {"name": "mistral-nemo", "base_url": "https://api.mistral.ai/v1",
     "model": "open-mistral-nemo", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 2,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"]},
    {"name": "mistral-3b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-3b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 2,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"]}
  ]
}
```

- 標準 run: map 7チャンクを3モデル並行で約80秒、
  reduce 約50秒、合計 **約2分**。3b を足すと map 約50秒、
  合計 **約1分半**。
- 1日の捌き: RPM だけなら律速にならないが、月次トークン枠が
  不明なので日次容量は「月次枠 ÷ 約98,000トークン/run ÷ 30日」
  の式でしか言えない。**専用前提でもここは不明なままで、
  Admin panel での月次枠確認が容量決定の鍵**である点は変わらない。
  むしろ専用で全量使う前提になった分、確認の優先度は上がる。
- 品質: 14b が日本語 TL 評価で最良という実測がある唯一の構成。
- 弱点: 枠の実態が読めない。主要モデルが上限0という実測は、
  Free の条件が予告なく変わり得ることの証拠でもある。

### 2.2 構成案B: Groq 中心（専用版）

専用前提では 120b を reduce に温存する理由が
「他用途のため」から「完成順序のため」に弱まるので、
120b も map に参加させる。reduce は3モデルのうち
最初に空いたものが担う（ただし日次予算の温存は 2.8 節）。

```json
{
  "workers": 3,
  "map_parallel": 6,
  "providers": [
    {"name": "groq-120b", "base_url": "https://api.groq.com/openai/v1",
     "model": "openai/gpt-oss-120b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 1,
     "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120},
    {"name": "groq-20b", "base_url": "https://api.groq.com/openai/v1",
     "model": "openai/gpt-oss-20b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 1,
     "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120,
     "stages": ["map"]},
    {"name": "groq-qwen", "base_url": "https://api.groq.com/openai/v1",
     "model": "qwen/qwen3.8-27b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 1,
     "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120,
     "stages": ["map"]}
  ]
}
```

- 標準 run: map 16チャンクを3モデル並行。ペーシング間隔
  約52.5秒が律速で map 約4分半、reduce 約1分、合計 **約5分半**
  （120b 温存版の約7分から短縮）。
- 1日の捌き: TPD 合計600,000トークン/日 ÷ 約112,000/run で
  **約5 run/日**。これが専用前提でも変わらない Groq の天井。
  RPD 合計3,000 は律速にならない。
- reduce 入力の切り詰めが品質面の代償。話題 JSON が
  約8,000〜11,000トークンある標準 run では、重みの低い話題から
  半分近くが落ちる。map の話題数を絞るプロンプト調整か、
  reduce の2段化が対処候補だが、トークンは増える。
- reasoning: gpt-oss は既定 medium で思考トークンが
  `max_output_tokens` を圧迫する。`reasoning_effort` を送れる
  設定追加が要る。qwen3.8-27b は既定 none で map 向き
  （ただし preview で入れ替わりが速い）。
- JSON: gpt-oss は JSON mode と structured outputs に対応。

### 2.3 構成案C: 混合・全モデル常時参加（推奨）

Mistral 3モデル（+3b 候補）と Groq 3モデルを全て常時参加させる。
map の主材料は Mistral サイズの大きなチャンクで、Groq は
チャンクを非対称に分割して小さい側を担う（2.5 節）。
reduce は 14b 優先、次に 120b、最初に空いた方が担う
（ヘッジ同時送信はしない）。

```json
{
  "workers": 3,
  "map_parallel": 6,
  "providers": [
    {"name": "mistral-14b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-14b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 2,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},
    {"name": "mistral-8b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-8b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 2,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"]},
    {"name": "mistral-nemo", "base_url": "https://api.mistral.ai/v1",
     "model": "open-mistral-nemo", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 2,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"]},
    {"name": "groq-120b", "base_url": "https://api.groq.com/openai/v1",
     "model": "openai/gpt-oss-120b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 1,
     "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120},
    {"name": "groq-20b", "base_url": "https://api.groq.com/openai/v1",
     "model": "openai/gpt-oss-20b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 1,
     "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120,
     "stages": ["map"]},
    {"name": "groq-qwen", "base_url": "https://api.groq.com/openai/v1",
     "model": "qwen/qwen3.8-27b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 1,
     "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120,
     "stages": ["map"]}
  ]
}
```

- 標準 run: map 7チャンク相当を6モデルで分担して約60秒、
  reduce 約30秒、合計 **約1分半**（案Aの約2分から短縮。
  3b を足せばさらに数十秒）。
- 1日の捌き: Groq の担当分は1 run あたり約25,000トークンで、
  TPD 合計600,000 は **約20 run/日分の補助**に相当する。
  それを超えると Groq が日次で止まり、Mistral のみの
  案A相当（約2分/run）に落ちるだけで、止まりはしない。
  全体の天井は Mistral 月次枠次第（不明。確認が鍵）。
- Groq の TPD は日次で消える（使わなければ失われる）一方、
  Mistral の月次枠は月内で繰り越せる。したがって配分は
  「品質優先で Mistral 主、Groq 補助」を基本としつつ、
  その日の Groq 残枠が余りそうなら Groq の担当割合を上げる
  （期限切れ前の使い切り）のが、専用枠の無駄のない使い方になる。
  逆に Mistral 月次枠が小さいと分かった場合は、Groq を
  主に寄せて Mistral を reduce と大きなチャンクに温存する
  配分に切り替える。配分比率は月次枠の実値で決める。

### 2.4 比較表（専用前提）

標準 run（1,000件）での見積もり。応答時間と品質は推測を含む。

| | A: Mistral 中心 | B: Groq 中心 | C: 混合・全参加（推奨） |
|---|---|---|---|
| 1 run の所要（並行時） | 約2分（3b 込み約1分半） | 約5分半 | 約1分半 |
| 捌ける run 数/日 | 不明（月次枠次第） | 約5（TPD 合計60万が天井） | Groq 補助は約20 run/日分、全体は Mistral 月次枠次第 |
| チャンク数 | 7 | 16 | 7（Groq 分は分割） |
| reduce 入力の切り詰め | なし | あり（話題が落ちる） | なし（サイズ見直し前提） |
| 品質の根拠 | 14b が日本語評価で最良（実測） | 未実測 | A と同じ |
| 枠の読みやすさ | 低い（組織ごとに違う） | 高い（公開値） | 中 |
| 主なリスク | Free 条件の変更 | TPD の小ささ | 構成の複雑さ、日次予算管理が要る |

### 2.5 チャンクサイズ問題と材料化の工夫

現行は「map 担当の最小入力・出力上限でチャンクを作る」
「reduce 担当の最小入力上限で話題を切り詰める」ため、
Groq を map に混ぜると全体のチャンクが Groq サイズ
（16チャンク）に揃い、固定分900×件数の無駄と
Mistral の大きな入力枠の未活用が起きる。専用前提で
全モデルを常時参加させるには、材料化の工夫が要る。
候補は3つ。

1. **控えをサイズ決定から外す**（従来案）:
   `use_when_wait_over_sec` 付きプロバイダを最小値計算から外す。
   ただし専用前提ではしきい値を撤廃するので、
   「控え」の印自体が消える。代わりに
   「サイズ決定に参加しない」印（例: `size_exempt: true`）を
   分離して持つ形になる。これだけでは Groq は大きなチャンクを
   受け取れず、常時参加にならない。
2. **大きなチャンクの非対称分割**（推奨）: チャンクは
   Mistral サイズ（7件）で作る。Groq の枠が空いていて
   Mistral が埋まっているとき、pending チャンクを
   Groq が受け取れる大きさ（本文約4,600トークン分）と
   残りに分割し、小さい側を Groq、残りを Mistral へ回す。
   `SplitChunk` は切り詰め対策として既にあり、分割の
   仕組み自体は再利用できる。小さい側は誰でも受け取れるので、
   分割しすぎても詰まらない（Mistral が小さいチャンクを
   担う効率低下だけ）。逆方向（小さいチャンクの結合）は
   仕組みが無いので、最初から大きく作って割る方が素直である。
3. **小さい単位で刻んで束ねる**: Groq サイズの単位
   （約65ノート、16単位）で刻み、Mistral へは2単位を
   1リクエストに束ねる。Mistral の入力枠11,100に対し
   2単位で9,200と約83%の利用率で、固定分の無駄も残る。
   割り当ては単純になるが、2 の方が効率が良い。
   プロバイダごとにチャンクサイズを変える完全な動的割り当て
   （ノートプールから担当分だけ切り取る）は最も効率的だが、
   DB チャンク claim（前メモ第3段階）とセットの大規模変更。

推奨は 2 + 1 の印の分離。reduce 側も同じで、話題予算は
14b の入力枠で決め、120b が担う場合はその入力予算に
収まる run のときだけ候補に入る（収まらなければ 14b 待ち。
話題を落としてまで 120b に回さない）。

あわせて、並行投入の配分判定（旧・控え判定の backlog 見積もり）は
「予想待ちがしきい値を超えたら控えを使う」から
「空いている枠に、品質優先順位と残枠（日次予算・期限）で
割り当てる」に置き換わる。予想待ちの見積もり自体は、
利用者への目安表示と日次予算の配分に使う。

### 2.6 品質と評価のやり方（専用枠の中で）

実測があるのは ministral-14b の日本語 TL 評価だけ。
Groq 側と ministral-3b の品質主張はすべて推測として扱う。
評価は専用枠の中で行う。枠の確保の仕方:

- Groq の TPD は日次で消えるので、その日の残枠が余る
  時間帯（リセット前）に評価を寄せれば、本番容量を
  ほぼ食わずに評価できる。日次予算の追跡（2.8 節）が
  あれば「残枠の何割まで評価に使ってよいか」を機械的に決められる。
- Mistral は月次枠なので評価分も月次消費になる。
  評価セット1回分（チャンク数件×モデル数）の上限を決め、
  月次枠の実値が分かるまでは小規模に留める。
- 評価リクエストも日次予算の追跡に数え、区別できる印を付ける。

評価の中身:

- 日本語 TL の評価セットを固定し、同じチャンク入力を
  各モデルへ送って比べる。測るのは JSON 有効率と再試行回数、
  話題の網羅（引用ノートの取りこぼし）、見出しの日本語の自然さ、
  所要時間、実際の入出力トークン（reasoning 分を含む）。
  ministral-3b はここで合否を決める。
- reduce は map 結果を固定してモデルだけ替える。
- `reasoning_effort` を送れる設定追加は評価の前提になる
  （gpt-oss の medium 既定のままでは出力枠の圧迫と
  所要時間が読みにくい）。

### 2.7 RequireLocal との両立

フォロワー限定ノートを含むチャンクと、その reduce は
`local: true` のプロバイダだけが担う。専用枠の構成でも、
local が無い構成では `include_followers` 自体が無効化される
現行仕様のまま。並行化では local の同時実行上限が律速に
なり得るが、これはプライバシー要件として緩めない。
local をチェーン先頭に置くと全リクエストが local へ行く
（現行例の形）ので、ホスト型を主にする構成では
「RequireLocal のときだけ使う」印（`local_only`）が
設定追加の候補になる。専用枠の配分・日次予算は
local には適用しない（枠の概念が無い）。

### 2.8 日次枠の管理（専用前提で新たに要るもの）

専用枠を使い切る前提では、「枠がいつ・どれだけ残っているか」を
fedisum 自身が知らないと、配分も延期もできない。現行の確認結果:

- `llm_state` にあるのは停止時刻（`until`）・連続失敗数・
  `disabled` だけで、消費量の追跡は無い。429 が来て初めて
  止まる形で、TPD の残量は分からない。
- レスポンスの `usage`（prompt / completion トークン）は
  クライアントが既に読んで `Response.InTok / OutTok` に
  入れているが、集計には使われていない。
- 利用者クォータは `runs_per_day`（既定3回、アカウント単位、
  24時間ローリング窓、daily は数えない）で、回数だけを見る。
  トークン量（ノート数）では重み付けされていない。

設計に含めるもの:

- **消費の追跡**: プロバイダごとに日次（Groq）と月次（Mistral）の
  リクエスト数・入出力トークンを DB に積算する。
  `llm_state` の JSON に足すか、`llm_usage` テーブル
  （provider × 期間キー）を新設するか。書き込みは LLM
  リクエストごとで、run あたり十数回程度なら負荷は小さい。
  推定値（ペーシング用）ではなく実測 `usage` を積む。
  429 の `x-ratelimit-remaining-*` ヘッダが取れる場合は
  実値で補正する。
- **予算の設定**: プロバイダごとに `rpd` / `tpd`（Groq）と
  月次上限（Mistral、実値が分かったら）を設定に持ち、
  残枠が次のリクエスト分を下回るプロバイダは配分から外す。
  全プロバイダが枠切れなら既存の `ErrBudget` 延期で
  リセット時刻まで待つ。リセット時刻は Groq の日次境界
  （UTC 0時と推測。429 ヘッダの reset 値で学習する形が確実）。
- **reduce 枠の温存（理由の付け替え）**: 他用途のためではなく、
  map が日次枠を使い切って「あと reduce 1回で完成」の run が
  翌日まで止まるのを避けるため。Groq 各モデルで TPD の
  一定割合（例: 15%）を reduce 用に残し、map はその手前で
  他モデルへ寄せる。14b についても、reduce 待ち run がある間は
  map への新規投入を後回しにする完成優先の配分が要る。
- **毎日のまとめ（daily）との関係**: daily は利用者が選んだ時刻
  （サーバー現地時間）に走り、`runs_per_day` には数えない。
  Groq のリセット（UTC 0時 = JST 9時と推測）直後は枠が
  満タンで、夕方〜夜に走る daily はその日の消費の後になる。
  daily を確実に届けるなら、daily 用に枠を温存するか、
  daily は Mistral 主で組むか、実行時刻の案内で
  リセット後に寄せるか、のいずれかが要る。
  run の期限は既定24時間なので、枠切れで翌リセットまで
  延期しても期限内には収まることが多いが、遅延通知の
  文言は「混み合っている」ではなく枠切れとして区別したい。
- **利用者間の公平性**: 専用枠は全体で有限なので、
  `runs_per_day` の回数クォータだけでは、大きな run
  （2,000件）ばかりの利用者が枠を食う形を防げない。
  当面は回数クォータ + 配分の公平性（run 間のラウンドロビン、
  前メモの優先順位）で足りるか、トークン重み付けクォータが
  要るかは、利用者数と枠の実値次第。枠切れ時の延期は
  全利用者に等しく効く形（先着で使い切らない配分）が望ましい。

## 3. 推奨と段階

1. 取得ゲート（decorator）と著者キャッシュの接続、
   passive フォロー先の優先度付き並行（同時2〜4）。
   本文キャッシュは pipeline 側の材料化層として、
   不変条件のテストとセットで入れる。
2. サイズ決定の印の分離（2.5 節の1）と大きなチャンクの
   非対称分割（2.5 節の2）、`reasoning_effort` 等の
   プロバイダ追加パラメータ。控え判定は無条件並行投入の
   配分判定に置き換える。
3. 日次予算の追跡と配分（2.8 節）。専用枠を使い切る前提では
   これが無いと Groq の TPD 切れを事前に避けられない。
4. 構成案C（全モデル常時参加）を既定の例として文書化し、
   案Bは「Mistral の枠が使えない場合の代替」として併記。
   `workers: 3`、`map_parallel: 6`、`max_concurrency` は
   Mistral 各2・Groq 各1から始める。
5. 品質評価（2.6 節、専用枠の残枠で実施）で Groq 側と
   ministral-3b の実測を取ってから、配分比率と
   3b の採否を確定する。Mistral 月次枠の実値確認は
   容量決定の前提として並行して進める。

## 4. おきの判断待ち事項

1. Mistral の月次枠を Admin panel で確認できるか
   （案A/C の日次容量と配分比率が決まる。専用前提で
   優先度が上がった）。
2. ministral-3b を map に参加させるか（品質評価で合否を
   決める前提で候補に入れるか、最初から外すか）。
3. サイズ決定の印の分離と非対称分割（2.5 節）を入れるか。
4. 日次予算の追跡（2.8 節）の形: `llm_state` 拡張か
   `llm_usage` テーブルか。reduce 温存の割合。
5. daily の枠確保の形（温存 / Mistral 主 / 時刻案内）。
6. フォロー一覧キャッシュを持つか（原則持たない案）。
7. 取得ゲートの既定値（ホスト同時数、開始間隔）と、
   `MaxPassive` を残すか取得ゲートへ寄せるか。
8. `local_only`（RequireLocal 専用プロバイダの印）を
   設定に追加するか。
9. structured outputs（JSON schema）のような
   プロバイダ固有機能をどこまで使うか。
10. OpenCode Zen の有料 DeepSeek を控えとして参加させるか
    （5 節。無料枠は API として使えないため対象外）。

## 5. OpenCode の無料枠（DeepSeek 等）は参加できるか（2026-12-06 追記）

結論: 無料枠は fedisum のプロバイダとしては参加できない。
有料の Zen（Console）経由なら通常の OpenAI 互換プロバイダ
として参加できる。

- 無料モデル（`deepseek-v4.1-flash-free` 等）は OpenCode の
  アプリ内でのみ使える。外部から API として呼ぶとゲートウェイが
  「OpenCode's free tier can only be used from within OpenCode」
  と拒否する（2026-10 の実測報告）。fedisum から OpenCode CLI を
  子プロセスとして叩く形は、この制限の回避になるうえ、
  日次上限が非公開・動的で、無料ロスター自体が期間限定で
  入れ替わるため、サービスの裏側に置くには不安定すぎる。
- 学習・保持はモデルごとに違う。DeepSeek V4.1 Flash Free と
  Hy4 Flash Free は zero retention・学習なしと明記されているが、
  Big Pickle や MiMo 系、Nemotron 系は「収集データがモデル改善に
  使われることがある」側。無料枠全体が学習なしなのではない。
- 有料 Zen の `deepseek-v4.1-flash` は API キーで呼べる通常の
  プロバイダで、zero retention。価格は時期により
  $0.12/$0.48〜$0.30/$1.20（入力/出力、100万トークンあたり）
  の報告がある。標準 run（入力約70,000、出力約10,000トークン）
  なら1回あたり数円未満で、Mistral の月次枠が読めない問題への
  保険として現実的。大きな文脈枠を持つが、引用の正確さのため
  チャンク分割自体は維持する前提。
- Go 契約（$10/月）がある場合: エンドポイント自体は
  OpenAI 互換（`https://opencode.ai/zen/go/v1`）で、キーも
  OpenCode 外で使える。ただし想定用途は「典型的な
  コーディングエージェントのトラフィック」で、検証済み
  クライアント（Claude Code / Codex / Hermes / Pi 等）が
  自前の User-Agent と安定した `x-opencode-session` を
  送る形。乱用監視もある。fedisum のような要約サービスの
  裏側はコーディング用途ではないので、技術的に繋がることと
  用途として許されることは別。DeepSeek は既定でブロック
  されており、Regions を Global にする必要がある点も含め、
  Go の余り枠を fedisum に回すのはグレーで、正式には
  Zen 従量か DeepSeek 直接 / OpenRouter が筋。
- 参加させるなら構成案Cの控え（reduce の第二候補、または
  Mistral 停止時の map 代替）として置くのが自然。品質は
  日本語TL評価（2.6 節）で実測してから決める。
