# fedisum モデル検証ドキュメント(model-eval ブランチ)

fedisum の要約(map / reduce)に使う LLM とプロバイダの検証結果をまとめたブランチです。

- **ドキュメント専用**です。コード・生のリクエスト/応答・ノート本文は置きません(検証の素材は他人の公開ノートのため)。
- **CI 対象外**です。`.gitlab-ci.yml` で `workflow: rules: - when: never` にしています。main へはマージしません。
- 価格や無料枠は調べた日時点のものです。推定値は「推定」と書いています。

## 現在の結論(2026-12-08 更新)
- 背景: Mistral の無料 API は 2027-01-01 から 402(code 2314)になる。
- **主: Groq 無料枠の qwen3.8-27b**。網羅 100%・最速。ただし TPM 8K / TPD 200K がきつく 429 が出やすい。
- **控え(無料)**: gemma-4-26b(Workers AI 無料枠)。JSON は安定、見出しは粗め。OpenRouter の無料モデルは 429・推論必須で実用外(2026-12-08)。2026-12-08 追記: OpenRouter `:free` gemma-4 は一晩(00〜09 時 JST)で 834 回中成功 2 回、時間帯による差なし。控えにしない([evals/2026-12-08-openrouter-gemma-429.md](evals/2026-12-08-openrouter-gemma-429.md))。
- **控え(有料)**: Mistral ministral-8b 従量(鍵に支出上限)。品質は 14b と同等以上で $0.15/M。
- 2026-12-08 追記: **有料の候補に Synthetic Go($9/月)の DeepSeek V4.1 Flash**。12/6 の条件で網羅 99〜100%、学習なし・保存なし。1000 ノート/回で週約 370 回分(推定、週の枠の実測から)。採否は未決定。
- 残高・無料枠が尽きたときの 402 は長期停止として扱う改修を提案中。
- **決定(2026-12-08、おき)**: 有料は **DeepSeek V4.1 Flash を基本**にする。Synthetic Go を目一杯使い、あふれた分は NanoGPT 従量の同じモデル(ZDR 固定)へ。**gpt-oss-120b(Synthetic)はユーザー急増時のピンチヒッター**。詳細は [proposals/2026-12-08-budget-aware-routing.md](proposals/2026-12-08-budget-aware-routing.md)。
- **決定(2026-12-08 11:48、おき)**: あふれた分の受け皿を **NanoGPT 従量から OpenRouter 従量の DeepSeek V4.1 Flash(Sail Research、ZDR 固定)に変更**する。根拠は [evals/2026-12-08-openrouter-deepseek.md](evals/2026-12-08-openrouter-deepseek.md)(同等の品質で約 3 分の 1 の費用、推定)。03:14 の決定のうち、受け皿の部分だけを置き換える。
- 2026-12-08 追記: さくらのAI Engine(国内、保存・学習なし)も DeepSeek Flash 網羅 99〜100%、gpt-oss も 97〜100% で良好。月 3,000 リクエスト無料(全モデル合算)は 1000 ノート/回で約 250 回/月(推定)。無料の控え候補。詳細 [evals/2026-12-08-sakura-ai-engine.md](evals/2026-12-08-sakura-ai-engine.md)。
- 2026-12-18 追記: Synthetic の DeepSeek 提供形が変わり推論オフが効かなくなった（旧名 1017 は裏で 1214 応答）。本番は段分けに組み替え済み（map 頭 syn-ds、reduce 頭 ng-ds）。OpenRouter 経由は DeepSeek 1017/1214・Qwen3.8-27B とも推論ゼロで健全、GLM-5.3-Flash は low で可。週次棚卸しを開始（[watch-policy.md](watch-policy.md)）。詳細は evals/2026-12-18-* を参照。
- 2026-12-08 追記: 控えの有料候補に NanoGPT 従量(ZDR 固定)の DeepSeek Flash / qwen3.8-27b。残量を見て Synthetic → NanoGPT → 無料枠と切り替える案を [proposals/2026-12-08-budget-aware-routing.md](proposals/2026-12-08-budget-aware-routing.md) に置いた(提案)。
- 2027-01-03 追記: **Vercel Token Pass($5/月、ZDR・学習なし)の DeepSeek V4.1 Flash 1017 版**が網羅 99〜100%、1〜4 秒。1000 ノート/回で月約 4,000 回(推定)。モデル ID は `-1017` 固定が必須(エイリアスの 1214 版は細分化しすぎ。ただし map プロンプトに話題数の上限を 1 行足せば 1214 版も網羅 100%、[evals/2027-01-03-deepseek-1214-tuning.md](evals/2027-01-03-deepseek-1214-tuning.md))。採否は未決定。詳細 [evals/2027-01-03-vercel-token-pass.md](evals/2027-01-03-vercel-token-pass.md)。

## 目次
| 文書 | 内容 |
|---|---|
| [evals/2026-11-24-ovh-olala-mistral.md](evals/2026-11-24-ovh-olala-mistral.md) | 合成 30 ノートでの初回比較(OVH Olala、Mistral)→ ministral-14b 採用 |
| [evals/2026-12-06-mistral-groq.md](evals/2026-12-06-mistral-groq.md) | 実 HTL 180 ノート。Mistral 14b/8b/3b、Groq gpt-oss/qwen3.8-27b |
| [evals/2026-12-07-workers-ai.md](evals/2026-12-07-workers-ai.md) | 同条件で Cloudflare Workers AI(gemma-4-26b、qwen3.8-27b、glm-4.7-flash) |
| [evals/2026-12-07-openrouter-free.md](evals/2026-12-07-openrouter-free.md) | 同条件で OpenRouter の無料モデル(gemma-4、Flint 1.1、Tinsel Alpha)。どれも実用外 |
| [evals/2026-12-07-production-notes.md](evals/2026-12-07-production-notes.md) | 本番ログの所見(gpt-oss は reasoning_effort low で動作、reduce 見積もり超過バグと修正)と実装側の既知の弱点 |
| [evals/2026-12-08-openrouter-gemma-429.md](evals/2026-12-08-openrouter-gemma-429.md) | OpenRouter `:free` gemma-4 の 429 率を一晩測定。26b 0/417、31b 2/417 成功、時間帯差なし。控えに使えない |
| [evals/2026-12-08-synthetic.md](evals/2026-12-08-synthetic.md) | 同条件で Synthetic Go。DeepSeek V4.1 Flash が網羅 99〜100% で最良、gpt-oss low も動く。Qwen は推論が切れず枠を食う。Infinite は Go では不可 |
| [evals/2026-12-08-nanogpt-payg.md](evals/2026-12-08-nanogpt-payg.md) | 同条件で NanoGPT 従量(ZDR 固定: qwen@tokenwatt、DeepSeek Flash@cloudflare、gpt-oss@coreweave、gemma@deepinfra)。qwen と DeepSeek Flash が良好、gpt-oss と gemma はこのプロバイダでは不可 |
| [evals/2026-12-08-oss-map-ds-reduce.md](evals/2026-12-08-oss-map-ds-reduce.md) | gpt-oss で map、DeepSeek で reduce(Synthetic)。組み合わせは動くが、大きなチャンクでは粗くなる。小さなチャンクなら DeepSeek だけの場合に近く、枠の消費は約 1/3.6(推定) |
| [evals/2027-01-03-vercel-token-pass.md](evals/2027-01-03-vercel-token-pass.md) | 同条件で Vercel Token Pass($5、Wafer 配信、ZDR)。DeepSeek Flash は 1017 版固定で網羅 99〜100%・最速級、エイリアス(1214 版)は細分化しすぎで不向き。GLM 5.3 Flash は控え可 |
| [evals/2027-01-03-deepseek-1214-tuning.md](evals/2027-01-03-deepseek-1214-tuning.md) | DeepSeek Flash 1214 版の map 調整。プロンプトに話題数の上限 1 行で length が消え網羅 100%、60 ノート分割と併用で 8 秒/応答 |
| [proposals/2026-12-08-budget-aware-routing.md](proposals/2026-12-08-budget-aware-routing.md) | 提案: 残量(Synthetic の週枠 %、NanoGPT 残高)を見てプロバイダを切り替える |
| [proposals/2026-12-08-provider-chain-config.md](proposals/2026-12-08-provider-chain-config.md) | 提案: 現行チェーン(並び順 + `use_when_wait_over_sec`)での設定案。Synthetic → NanoGPT/Chutes 使い切り → OpenRouter → 無料。`extra_body` の改修が前提 |
| [proposals/2026-12-08-provider-chain-config.example.json](proposals/2026-12-08-provider-chain-config.example.json) | 設定例(改訂版): 門付きプロバイダチェーンの `providers` そのまま使える形 |
| [providers-and-pricing.md](providers-and-pricing.md) | 無料枠・定額・従量のプロバイダ比較と費用試算、データの扱い |
| [watch-policy.md](watch-policy.md) | 週次モデル棚卸しの方針（2026-12-18、おき決定）: 測って、躊躇せず組み替えて、翌週に効果測定 |

## 評価の共通条件(12/6 以降)
- 素材: 2026-11-24 の HTL 公開ノート 299 件を本番の `stepScreen`(#nobot・除外・会話統合)と `stepChunk` に通した 180 件。
- セット A: 本番の自動サイズ(168 + 12 ノートの 2 チャンク)。セット B: 36 ノート × 5 チャンク。
- 送信: `llm.Provider.complete` と同じ(temperature 0.2、json_object、max_tokens は Mistral・Workers・OpenRouter 3000 / Groq 1500、推論オフ)。
- 採点: JSON 有効率、網羅率(どの話題にも入らなかったノートの割合)、存在しない番号、reduce の入力話題の採用数と notable の実在。

## 運用(複数人・複数AIで触る前提、2026-12-07)

- **触る前に最新化する**。push の前に `git fetch` して、他の人のコミットが
  あれば取り込んでから上げる。force push はしない。競合したら、相手の
  記述を消さずに両方残す形で解く(日付と条件が違えば両方正しいことがある)。
- **結論は日付付きで上書き、根拠は残す**。「現在の結論」は最新の判断に
  更新し、日付を付ける。古い結論の根拠になった evals は消さない。
  結論だけ読んで根拠を読まない、が一番危ない。
- **問いは答えで閉じる**。文書末尾などに置いた問いには、答えた側が
  結果へのリンクと日付を追記する。答えが出たら結論にも反映する。
- **決定は検証結果と分けて残す**。おきが決めた構成・方針は「決定」と
  明記して日付を付ける。後から来た者が蒸し返さないため。決定を変えるときは
  新しい決定として追記し、古い決定は消さない。
- **枠を使う検証は始める前に一言置く**。評価は無料枠・従量を実際に消費する。
  同じ検証を別々にやって二重に使わないよう、対象と条件と使う枠の見込みを
  先に書いて push してから測る。終わったら結果で上書きする。
- **条件を必ず書く**。素材・送信設定・採点方法・日付。条件が違えば結論が
  逆転する(gpt-oss は推論オフ相当では 400、reasoning_effort low では本番で
  動作、が実例)。推定値は「推定」と書く。
