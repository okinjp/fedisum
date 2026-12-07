# Chutes Qwen4-35B-A3B-TEE 同条件評価(2026-12-08)

状態: **測定済み(2026-12-08 03:40)**

## 対象
- `Qwen/Qwen4-35B-A3B-TEE`(Chutes 従量、confidential_compute: true)。単価は /v1/models の 2026-12-08 時点の値で、入力 $0.039、キャッシュ $0.0029、出力 $0.29(/M)。
- 思考はオフ(`chat_template_kwargs.enable_thinking=false`)。

## 条件
- 12/6〜12/8 と同じ入力・プロンプト・採点・再試行。map A(2 チャンク)、map B(5 チャンク)、reduce。temperature 0.2、max_tokens 3000、`response_format: json_object`。

## 費用の見込み
- 8 リクエスト+再試行で $0.01 未満(推定)。

## データの扱い
- Chutes のプライバシーポリシー(2026-11-01)によれば、入出力は学習・蒸留・評価に使わず、API の内容も保存しない。TEE モデルなので、第三者 Model Provider による保持の対象外。

## 追加の宣言(2026-12-08 03:37、残高 $1 の範囲で)
- 追加の対象(どれも TEE で、単価は入力/出力 per M):`thinkingmachines/Inkling-2-Mini-TEE`($0.025/$0.10)、`google/gemma-4-26B-A4B-it-TEE`($0.045/$0.165)、`Qwen/Qwen3.8-27B-TEE`($0.034/$1.25)。
- 条件は上と同じで、思考はオフ(`enable_thinking=false`)。
- 見込み:モデルあたり 8 リクエスト+再試行で、合計 $0.02 未満(推定)。

## 結果(2026-12-08、思考オフ、各 1 回)
| モデル | JSON | 網羅 A | 網羅 B | reduce 採用 | 秒/応答 | 1000ノート/回(A+reduce、推定) | $12/月・1日1回で(推定) |
|---|---|---|---|---|---|---|---|
| Qwen4-35B-A3B-TEE | 8/8 | 99% | 100% | 13/16 | 約5 | $0.0060 | 約66人 |
| gemma-4-26B-A4B-it-TEE | 8/8 | 99% | 100% | 15/16 | 約6 | $0.0042 | 約96人 |
| Qwen3.8-27B-TEE | 8/8 | 100% | 100% | 15/16 | 約11〜19 | $0.0248 | 約16人 |
| Inkling-2-Mini-TEE | 1/8 | 7% | 0% | × | 約30 | - | 不可 |

- Inkling は 7/8 が max_tokens 3000 で打ち切られ、content は空だった。思考オフの指定が効いていないとみられる(推定)。
- 見出しの粒度は、Qwen4 が最も細かい(A 21 話題、B 54 話題)。gemma と Qwen3.8 は reduce で 6 話題にまとめる。
- 比較:NanoGPT の DeepSeek V4.1 Flash は $0.0087/1000ノート(推定)。Chutes の Qwen4 はその約 0.7 倍、gemma は約 0.5 倍。
- 単価は /v1/models の 2026-12-08 時点の値。品質は 1 回の測定だけなので、ばらつきは未評価。
- 生データ:作業環境 work/eval/2026-12-08-chutes/。

## 追加の宣言(2026-12-08 03:45)
- 対象:`dealignai/GLM-5.3-Flash-UNCENSORED-TEE`。第三者による調整版で、TEE。単価は入力 $0.12、出力 $0.45(per M)。
- 条件は上と同じで、思考はオフ(`enable_thinking=false`)。
- 見込み:8 リクエストと再試行で $0.01 未満(推定)。

## GLM-5.3-Flash-UNCENSORED-TEE の結果(2026-12-08 04:00)
- **不可**。JSON が有効だったのは 1/8、網羅は A 7%・B 0%。map の大半で推論が max_tokens 3000 を使い切り(finish length、content 空)、504(upstream deadline、120 秒)も 3 回出た。1 応答は約 30〜80 秒。
- 推論のオフを `enable_thinking=false`、`thinking:{type:disabled}`、`reasoning_effort:none` の 3 通りで試したが、どれでも推論は止まらなかった(短文の検証で 68〜236 tok 出た)。
