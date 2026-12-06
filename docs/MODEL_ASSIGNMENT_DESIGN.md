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

## 2. Mistral と Groq のモデル割り振り

### 2.1 構成案A: Mistral 中心（現行例の並行版）

14b を主（map + reduce）、8b / nemo を map 控え。
並行化に合わせて控えのしきい値を下げる
（直列前提の300/600秒では、並行でも控えがほとんど使われない）。

```json
{
  "workers": 2,
  "map_parallel": 3,
  "providers": [
    {"name": "mistral-14b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-14b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 1,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},
    {"name": "mistral-8b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-8b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 1,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"], "use_when_wait_over_sec": 60},
    {"name": "mistral-nemo", "base_url": "https://api.mistral.ai/v1",
     "model": "open-mistral-nemo", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 1,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"], "use_when_wait_over_sec": 120}
  ]
}
```

- 標準 run: map 7チャンクを3モデル並行（開始間隔30秒×3枠）で
  約80秒、reduce は 14b の次枠で約30秒待ち+20秒。
  合計 **約2分**（直列・控えなしの約5分20秒から短縮）。
- 1日の捌き: RPM だけなら合計6開始/分で律速にならないが、
  月次トークン枠が不明なので日次容量は
  「月次枠 ÷ 約98,000トークン/run ÷ 30日」の式でしか言えない。
  Admin panel の実値確認が前提条件になる。
- 品質: 14b が日本語 TL 評価で最良という実測がある唯一の構成。
  map の一部が 8b / nemo に回る混在は現行でも起きている。
- 弱点: 枠の実態が読めない。主要モデルが上限0という実測は、
  Free の条件が予告なく変わり得ることの証拠でもある。

### 2.2 構成案B: Groq 中心

120b を reduce 専用に温存し、map は 20b と qwen で分担する。

```json
{
  "workers": 2,
  "map_parallel": 4,
  "providers": [
    {"name": "groq-120b", "base_url": "https://api.groq.com/openai/v1",
     "model": "openai/gpt-oss-120b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 1,
     "max_input_tokens": 6500, "max_output_tokens": 1500, "timeout_sec": 120,
     "stages": ["reduce"]},
    {"name": "groq-20b", "base_url": "https://api.groq.com/openai/v1",
     "model": "openai/gpt-oss-20b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 2,
     "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120,
     "stages": ["map"]},
    {"name": "groq-qwen", "base_url": "https://api.groq.com/openai/v1",
     "model": "qwen/qwen3.8-27b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 2,
     "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120,
     "stages": ["map"]}
  ]
}
```

- 標準 run: map 16チャンクを2モデル並行。1件のペーシング間隔
  約52.5秒が律速で、map 約6分20秒、reduce は入力を
  予算5,600（6,500−900）に切り詰めて約1分。
  合計 **約7分**。120b も map に回せば約4分半だが、
  reduce の温存と引き換えになる。
- 1日の捌き: TPD が律速。map 2モデルの合計400,000トークン/日を
  map 分約100,000トークン/run で割って **約4 run/日**。
  120b も map に使えば約5 run/日だが reduce 枠を食う。
  RPD 1,000 は律速にならない（17リクエスト/run で約58 run 分）。
- reduce 入力の切り詰めが品質面の代償。話題 JSON が
  約8,000〜11,000トークンある標準 run では、重みの低い話題から
  半分近くが落ちる。map の話題数を絞るプロンプト調整か、
  reduce の2段化（話題をグループごとに統合してから最終統合）が
  対処候補だが、リクエスト数とトークンは増える。
- reasoning: gpt-oss は既定 medium で思考トークンが
  `max_output_tokens` を圧迫する。現行クライアントは
  `reasoning_effort` を送れないので、map では low を送れる
  設定追加（プロバイダごとの追加パラメータ）が要る。
  qwen3.8-27b は既定 none で思考なし、map 向きの素性は良い
  （ただし preview で、モデル入れ替わりが速い）。
- JSON: gpt-oss は JSON mode と structured outputs に対応。
  現行の `json_mode: true`（json_object）で足りるが、
  schema 固定の structured outputs に寄せると JSON 再試行が
  減る可能性がある（プロバイダ固有機能をどこまで使うかは判断事項）。

### 2.3 構成案C: 混合（推奨）

map は Mistral の大きな入力枠で少なく大きく、reduce は
Mistral 14b 主・Groq 120b 控え。Groq の枠は
「Mistral が止まったとき」と「reduce の待ちが長いとき」に温存する。

```json
{
  "workers": 2,
  "map_parallel": 3,
  "providers": [
    {"name": "mistral-14b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-14b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 1,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},
    {"name": "mistral-8b", "base_url": "https://api.mistral.ai/v1",
     "model": "ministral-8b-latest", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 1,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"], "use_when_wait_over_sec": 60},
    {"name": "mistral-nemo", "base_url": "https://api.mistral.ai/v1",
     "model": "open-mistral-nemo", "api_key_env": "MISTRAL_API_KEY",
     "json_mode": true, "rpm": 2, "max_concurrency": 1,
     "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180,
     "stages": ["map"], "use_when_wait_over_sec": 120},
    {"name": "groq-120b", "base_url": "https://api.groq.com/openai/v1",
     "model": "openai/gpt-oss-120b", "api_key_env": "GROQ_API_KEY",
     "json_mode": true, "rpm": 30, "tpm": 8000, "max_concurrency": 1,
     "max_input_tokens": 6500, "max_output_tokens": 1500, "timeout_sec": 120,
     "stages": ["reduce"], "use_when_wait_over_sec": 180}
  ]
}
```

- 標準 run は案Aと同じ **約2分**。Groq は通常使われず、
  Mistral が日次／月次で止まったときに reduce だけでも
  完成させられる（map は Mistral の復帰待ちになる。
  Groq に map 控えを足すとチャンクが小さくなる問題は 2.5 節）。
- Groq の TPD 消費は reduce のみで約11,000トークン/run、
  控えとしてなら1日十数 run 分の温存になる。
- 前提条件: 2.5 節のサイズ決定の見直しが無いと、
  Groq 120b の入力予算6,500が reduce の話題予算を
  5,600に切り詰めてしまう（案Bと同じ代償が常時発生する）。

### 2.4 比較表

標準 run（1,000件）での見積もり。応答時間と品質は推測を含む。

| | A: Mistral 中心 | B: Groq 中心 | C: 混合（推奨） |
|---|---|---|---|
| 1 run の所要（並行時） | 約2分 | 約7分（120b も map で約4分半） | 約2分 |
| 捌ける run 数/日 | 不明（月次枠次第） | 約4（120b 併用で約5） | Mistral 次第。Groq は控えで十数 run 分 |
| チャンク数 | 7 | 16 | 7 |
| reduce 入力の切り詰め | なし | あり（話題が落ちる） | サイズ見直しが前提 |
| 品質の根拠 | 14b が日本語評価で最良（実測） | 未実測。120b は推測で高品質 | A と同じ |
| 枠の読みやすさ | 低い（組織ごとに違う） | 高い（公開値） | 中 |
| 主なリスク | Free 条件の変更 | TPD の小ささ、preview の入れ替わり | 構成の複雑さ |

### 2.5 サイズ決定の見直し（割り振りの前提）

現行は「map 担当の最小入力・出力上限でチャンクを作る」
「reduce 担当の最小入力上限で話題を切り詰める」ため、
控えとして小さいプロバイダを1つ足すだけで全体が小さくなる。
割り振りを自由にするには、次のどちらかが要る。

1. **控えをサイズ決定から外す**: `use_when_wait_over_sec` 付き
   プロバイダは `MaxInputTokensFor` / `MaxOutputTokensFor` の
   最小値計算に入れない。控えに回ったリクエストが大きすぎれば
   現行通りそのプロバイダは飛ばされ（`Complete` の入力上限
   チェック）、次の候補か延期になる。map では「控えが使えない
   チャンクがある」ことを許容する代わりに、主の大きさを保てる。
   Groq を map 控えにしても大きなチャンクは送れないので、
   控えとしての価値は小さいチャンクと reduce に限られる。
2. **チャンクをプロバイダ別に作る**: map の割り当て時に
   チャンクを分割・結合する。公平性と進捗管理が複雑になり、
   DB チャンク claim（前メモ第3段階）とセットの話になる。

推奨は1。実装は小さく、案Cの前提条件を満たす。
あわせて、控え判定の backlog 見積もりも並行化に合わせて
見直しが要る。現行の予想待ちは開始間隔（rpm）だけを見ており、
TPM 律速の Groq や同時実行上限で待つ分が入っていない。
予想待ちは「プロバイダごとに、開始間隔・TPM・同時実行上限の
どれで待つか」を織り込んだ形にし、backlog は件数ではなく
残トークン量でも数えるのが素直である。

### 2.6 品質と評価のやり方

実測があるのは ministral-14b の日本語 TL 評価だけ。
Groq 側の品質主張はすべて推測として扱う。評価するなら:

- 日本語 TL の評価セット（既存の評価で使った素材があればそれ）を
  固定し、同じチャンク入力を各モデルへ送って比べる。
  測るのは JSON 有効率と再試行回数、話題の網羅（引用ノートの
  取りこぼし）、見出しの日本語の自然さ、所要時間、
  実際の入出力トークン（reasoning 分を含む）。
- reduce は map 結果を固定してモデルだけ替える。
  話題の統合漏れと見出し品質を見る。
- 評価の API 消費は本番枠と分ける。てんぷろんの Groq コネクタの
  枠を fedisum 評価に使う前提にはしない。評価用に別途
  キーを用意するか、Mistral 側の枠で評価するかを先に決める。
- `reasoning_effort` を送れる設定追加は評価の前提になる
  （gpt-oss の medium 既定のままでは出力枠の圧迫と
  所要時間が読みにくい）。

### 2.7 RequireLocal との両立

フォロワー限定ノートを含むチャンクと、その reduce は
`local: true` のプロバイダだけが担う。Mistral / Groq の
どちらを主にする構成でも、local が無い構成では
`include_followers` 自体が無効化される現行仕様のまま。
並行化では local の同時実行上限が律速になり得るが、
これはプライバシー要件として緩めない。
local をチェーン先頭に置くと全リクエストが local へ行く
（現行例の形）ので、ホスト型を主にする構成では local を
`stages` なしの最後尾に置くか、RequireLocal 専用の
置き方を文書化する必要がある。現行のチェーン順序だけでは
「通常はホスト型、RequireLocal のときだけ local」を
表現できない（local が先にあれば常に local が選ばれる）。
`local_only` のような「RequireLocal のときだけ使う」印が
設定追加の候補になる。

## 3. 推奨と段階

1. 取得ゲート（decorator）と著者キャッシュの接続、
   passive フォロー先の優先度付き並行（同時2〜4）。
   本文キャッシュは pipeline 側の材料化層として、
   不変条件のテストとセットで入れる。
2. サイズ決定から控えを外す（2.5 節の1）と、
   `reasoning_effort` 等のプロバイダ追加パラメータ。
3. 構成案Cを既定の例として文書化し、案Bは
   「Mistral の枠が読めない／使えない場合の代替」として併記。
   どちらも `workers: 2`、`map_parallel: 3〜4`、
   `max_concurrency` はプロバイダごとに1〜2から始める。
4. 品質評価（2.6 節）で Groq 側の実測を取ってから、
   既定の割り振りを確定する。

## 4. おきの判断待ち事項

1. 構成案は C（混合）でよいか。Mistral の月次枠を
   Admin panel で確認できるか（案A/C の日次容量が決まる）。
2. Groq の品質評価をやるか。やる場合の API 枠の用意の仕方。
3. サイズ決定から控えを外す見直し（2.5 節）を入れるか。
   控えが大きなチャンクを担えない代償の許容。
4. フォロー一覧キャッシュを持つか（原則持たない案）。
   持つ場合の TTL と可視性再確認の形。
5. 取得ゲートの既定値（ホスト同時数、開始間隔）と、
   `MaxPassive` を残すか取得ゲートへ寄せるか。
6. `local_only`（RequireLocal 専用プロバイダの印）を
   設定に追加するか。
7. structured outputs（JSON schema）のような
   プロバイダ固有機能をどこまで使うか。
8. OpenCode Zen の有料 DeepSeek を控えとして参加させるか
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
