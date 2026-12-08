# 提案: プロバイダチェーンの設定案(2026-12-08 12:05)

状態: **提案**。fedisum origin/main(dbbd1cf)の設計に合わせて作った設定案。決定(2026-12-08 03:14 と 11:48)を前提とする。fedisum 本体への反映は fedisum 側で判断する。

## 狙い
1. **本命**: Synthetic Go の DeepSeek V4.1 Flash を目一杯使う。定額なので、使わなかった週枠は無駄になる。
2. **使い切り**: 今後使う見込みが低い NanoGPT($0.99)と Chutes(約 $1 弱)の残高を、あふれた分で先に消化する。Chutes の財務(2026-12-08 調査、DefiLlama ほか): 月収益は 2026-01〜05 が約 $44〜50 万、06〜08 が約 $38 万で、09 以降は非公開。TAO 補助は縮小し、サブスクは終了、新しい CEO が就任。外部からの資金・負債はない(公式)。
3. **受け皿**: OpenRouter の DeepSeek(Sail、ZDR 固定)。決定(11:48)のとおり。キーの月上限($1)が支出のブレーキになる。
4. **急増時**: gpt-oss-120b(Synthetic)を、混雑時だけ使う控え(`use_when_wait_over_sec`)にする。決定(03:14)の「ピンチヒッター」をこの仕組みに当てはめる。
5. **無料の控え**: Workers AI gemma → Groq qwen → Mistral(無料は 2026-12-31 まで)。

fedisum のチェーンは「並び順に試し、429・401/403・モデル消失で止まったものは飛ばす」ので、**並び順そのものが方式になる**。残量 API で閾値を見る案([budget-aware-routing](2026-12-08-budget-aware-routing.md))は、この設定では使わない。必要になれば後から足せる。

## 並び順
| 順 | name | 担当 | 役割 | 外れる条件 |
|---|---|---|---|---|
| 1 | syn-ds | 全段 | 本命(定額) | 週枠・5 時間枠の 429 |
| 2 | ng-ds | 全段 | 使い切り(同じモデルなので文体が変わらない) | 残高切れ(402 の見込み、未確認) |
| 3 | ch-gemma | 全段 | 使い切り | 残高切れ(402 の見込み、未確認) |
| 4 | or-ds | 全段 | 受け皿(従量、決定) | 月上限 $1 / 残高切れ |
| 5 | syn-oss | 全段・混雑時のみ | 急増時の控え(`use_when_wait_over_sec`) | 待ちが閾値以下なら使わない |
| 6 | cf-gemma | 全段 | 無料の控え | 1 万 Neurons/日 |
| 7 | groq-qwen | 全段 | 無料の控え | TPM / 日次 |
| 8 | mistral-14b | 全段 | 無料の控え(2026-12-31 まで) | 2027-01-01 から 402。外してよい |

- NanoGPT と Chutes は、残高が尽きると以後は外れて、自然に 4 番に移る。
- 2 番と 3 番を入れたくなくなったら、その 2 項目を消すだけで決定どおりの構成(1 → 4)になる。

## 設定案(providers 部分)
`extra_body` は **未実装**(下の「必要な改修」1)。キーは環境変数で渡す。値は例。

```json
"providers": [
  {"name": "syn-ds", "base_url": "https://api.synthetic.new/openai/v1",
   "model": "hf:deepseek-ai/DeepSeek-V4.1-Flash-1017", "api_key_env": "SYNTHETIC_API_KEY",
   "json_mode": true, "reasoning_effort": "none",
   "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},

  {"name": "ng-ds", "base_url": "https://nano-gpt.com/api/v1",
   "model": "deepseek/deepseek-v4.1-flash-1017", "api_key_env": "NANOGPT_API_KEY",
   "json_mode": true, "reasoning_effort": "none",
   "extra_body": {"provider": {"only": ["cloudflare"], "allow_fallbacks": false, "zdr": true}},
   "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},

  {"name": "ch-gemma", "base_url": "https://llm.chutes.ai/v1",
   "model": "google/gemma-4-26B-A4B-it-TEE", "api_key_env": "CHUTES_API_KEY",
   "json_mode": true, "reasoning_effort": "off",
   "extra_body": {"chat_template_kwargs": {"enable_thinking": false}},
   "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},

  {"name": "or-ds", "base_url": "https://openrouter.ai/api/v1",
   "model": "deepseek/deepseek-v4.1-flash-1017", "api_key_env": "OPENROUTER_API_KEY",
   "json_mode": true, "reasoning_effort": "off",
   "extra_body": {"reasoning": {"effort": "none"},
                  "provider": {"order": ["sail-research"], "allow_fallbacks": false, "zdr": true, "data_collection": "deny"}},
   "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},

  {"name": "syn-oss", "base_url": "https://api.synthetic.new/openai/v1",
   "model": "hf:openai/gpt-oss-120b", "api_key_env": "SYNTHETIC_API_KEY",
   "json_mode": true, "reasoning_effort": "low", "use_when_wait_over_sec": 900,
   "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},

  {"name": "cf-gemma", "base_url": "https://api.cloudflare.com/client/v4/accounts/<ACCOUNT_ID>/ai/v1",
   "model": "@cf/google/gemma-4-26b-a4b-it", "api_key_env": "CF_API_TOKEN",
   "json_mode": true, "reasoning_effort": "off",
   "extra_body": {"chat_template_kwargs": {"enable_thinking": false}},
   "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180},

  {"name": "groq-qwen", "base_url": "https://api.groq.com/openai/v1",
   "model": "qwen/qwen3.8-27b", "api_key_env": "GROQ_API_KEY",
   "json_mode": true, "rpm": 30, "tpm": 8000,
   "max_input_tokens": 5500, "max_output_tokens": 1500, "timeout_sec": 120},

  {"name": "mistral-14b", "base_url": "https://api.mistral.ai/v1",
   "model": "ministral-14b-latest", "api_key_env": "MISTRAL_API_KEY",
   "json_mode": true, "rpm": 2,
   "max_input_tokens": 12000, "max_output_tokens": 3000, "timeout_sec": 180}
]
```

- 各値の根拠は、同じ条件で行った評価(temperature 0.2、json_object、max_tokens 3000)。モデル ID・推論オフの渡し方・プロバイダ固定は、評価で通った要求と同じにした。
  - [synthetic](../evals/2026-12-08-synthetic.md)
  - [nanogpt-payg](../evals/2026-12-08-nanogpt-payg.md)
  - [chutes-qwen4](../evals/2026-12-08-chutes-qwen4.md)
  - [openrouter-deepseek](../evals/2026-12-08-openrouter-deepseek.md)
  - [workers-ai](../evals/2026-12-07-workers-ai.md)
- base_url は評価で使った値と同じ(Synthetic `https://api.synthetic.new/openai/v1`)。
- チャンクの大きさは先頭(syn-ds)の枠で決まる。groq-qwen は出力の枠が小さいので、大きなチャンクは送られず、分割された分だけを受け持つ(既存の仕様)。
- `use_when_wait_over_sec: 900` は仮の値。「急増」の判定基準は未決なので、この値がその代わりになる。

## 必要な改修(fedisum 側)
1. **`extra_body`(必須)**: 設定に書いたオブジェクトを、要求の本文にそのまま合成する。これがないと、OpenRouter と NanoGPT でプロバイダを固定できず、ZDR 以外のプロバイダに流れるおそれがある。Chutes と CF の gemma も推論を止められない。小さな変更の見込み(推定)。
   - 回避策: OpenRouter はアカウント設定で ZDR を強制できる。ただし、プロバイダの固定と推論オフは、設定だけでは保証されない(推定)。
2. **402 を長期停止として扱う(推奨)**: 今は 402 が「その呼び出しだけ飛ばす」扱いで、残高切れのプロバイダにも毎回要求を送る。課金はされないが、遅れとログのノイズになる。401/403 と同じく一日止めて警告すれば、使い切ったものが静かに外れる。Mistral の 2027-01-01 以降もこれで片づく。
3. 改修 1 が入るまでは、2 番・3 番・6 番を外し、4 番は OpenRouter 側の ZDR 強制で代用する、という段階的な入れ方ができる。

## 安全面
- 支出の上限: OpenRouter はキーの月上限($1)、NanoGPT と Chutes はプリペイド残高まで。Synthetic は定額。どこも上限を超えて請求されない。
- 学習・保存: 全段が「学習なし」。NanoGPT と OpenRouter は ZDR 固定、Chutes は TEE。ただし Chutes の TEE には監査で穴が指摘されている(2026-10 の第三者レビュー)。対象は公開ノートだけなので許容範囲(推定)。
- 段が替わると要約の文体が変わる。1・2・4 番は同じモデル。3 番の gemma は見出しがやや粗い。

## 置かれた問い
- NanoGPT と Chutes が残高切れのときに返すステータス(402 か別の値か)。未確認。
- gpt-oss で map、DeepSeek で reduce の組み合わせ(急増時の節約案)→ 2026-12-08 に回答: [evals/2026-12-08-oss-map-ds-reduce.md](../evals/2026-12-08-oss-map-ds-reduce.md)。小さなチャンクなら使えるが、大きなチャンクでは粗くなる。チャンクの大きさを切り替えるには改修が必要。
- `use_when_wait_over_sec` の値と、OpenRouter の月上限を $1 から上げるか。

## 実装側の所見(2026-12-08、てんぷろん)

設定案と必要な改修 1・2 を実装側で確認した。`extra_body` と 402 の長期停止は
fedisum 側で実装する(おき承認済み、2026-12-08)。あわせて、設定案を
そのまま置いた場合の挙動で気づいた点:

- **`use_when_wait_over_sec: 900` の syn-oss は、急増では発動しにくい**。
  待ち推定は「前の無条件プロバイダが空く時刻 − 現在 + backlog × 60 / 前段の
  合計 rpm」で、前段(syn-ds〜or-ds)に rpm が無いと backlog の項が入らない
  (無制限に並行できる前提になる)。発動するのは前段が 429 等で長く止まって
  いる場合が中心で、「混んでいるが流れている」急増では待ち推定が小さいまま
  syn-oss を飛ばし、cf-gemma 以降へ進む。ピンチヒッターを急増で効かせるなら、
  推定に backlog を入れる改修か、前段に実効 rpm を書く運用が要る。
- **rpm / tpm の無いプロバイダは同時実行 1 件**。map の並行はプロバイダごとに
  1 件ずつ広がる形になる(syn-ds・ng-ds・ch-gemma・or-ds・cf-gemma が各 1、
  groq-qwen と mistral はペーシングから導出)。Synthetic の 5 時間 500
  requests は設定に書く場所が無く、429 で止まって学ぶ形になる。
- チャンクは先頭 syn-ds の枠(12000 / 3000)で決まり、今の mistral 先頭と
  同じ大きさ。groq-qwen(5500 / 1500)は大きなチャンクを受けず、分割された
  分だけを受け持つ既存仕様のまま。
- 402 の長期停止は 401/403 と同じ扱い(1 日止めて警告)に寄せる。
  残高を補充したら翌日には自然に戻る。使い切った ng-ds / ch-gemma は
  毎日 1 回だけ 402 を踏んで静かに外れ続ける。

### 改修の進捗(2026-12-08、てんぷろん)

必要な改修 1(`extra_body`)と 2(402 の長期停止)は実装済み。
ブランチ `tenpu/extra-body-402`(`d04f8c6`)で実装し、2026-12-08 に main へ合流済み(マージ `c3406e6`、push 済み)。
`extra_body` は fedisum 自身のキー(model / messages / temperature /
max_tokens / response_format / reasoning_effort / stream)を検証で弾き、
合成でも fedisum 側が勝つ。`fedisum check` の表に extra_body のキー一覧が
出る(値は出さない)。設定案の syn-ds / or-ds / cf-gemma の3件で
check が通ることを確認済み。402 は 401/403 と同じく1日停止+警告。
