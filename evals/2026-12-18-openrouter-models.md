# OpenRouter 経路のモデル確認（2026-12-18、てんぷろん）

「OpenRouter 側の推論もモデル変更で壊れていないか」の確認と、乗り換え候補の一次測定。
各モデルに reduce（作り物の40話題）と map（実素材36件×2）を本番形で送信。

| モデル | reduce | map | 推論 | 備考 |
|---|---|---|---|---|
| deepseek-v4.1-flash-1017（Sail固定） | stop 3.1s $0.0002 | 35/36, 36/36 | 0 | 応答モデル名も 1017 のまま（Synthetic と違い本物を出す） |
| deepseek-v4.1-flash-1214（Sail固定） | stop 3.2s | 36/36、2回目が上流429 | 0 | OR 経由なら 1214 でも推論ゼロで健全 |
| qwen3.8-27b（Tenstorrent） | stop 5.7s、from 36/40 | 36/36 ×2、最速級 | 0 | OR では推論オフが効く。単価は DeepSeek の3〜5倍だが絶対額は小さい |
| gpt-oss-120b（Crusoe, low） | stop、from 31/40 | 24/36, 33/36 | 724 | 網羅が粗いのは 12/8 と同じ傾向 |
| glm-5.3-flash | **400** | **400** | — | "Reasoning is mandatory for this endpoint and cannot be disabled" — 推論必須で不採用 |

気づき:
- OpenRouter の推論オフ契約はモデルごとに効く/効かないが明確（GLM は明示的に拒否）。壊れているのは Synthetic の DeepSeek 提供形だけ、という切り分けが強まった。
- DeepSeek の reduce は from の被覆が 10/40 と低かった。ただし入力は作り物の定型文40件で、モデルが「重複」とみなして代表だけ残した可能性がある。実素材での再確認が要る（本番の ng-ds reduce も同じモデルのため、実害があるなら既に出ている話になる）。
- 乗り換え候補の一次結論: 主軸は DeepSeek（OR/NanoGPT 経由）、Qwen3.8-27B（OR 経由）が品質面の対抗馬。

## 追補: GLM の low と、推論の切り落とし可否（同日）
- GLM-5.3-Flash を reasoning low で再測: reduce stop（推論470、from 23/40）、map 36/36 ×2（推論1と410、提供元でばらつく）。推論の税は数百トークン級で、候補としては成立する。単価は DeepSeek より高く Qwen と同程度。
- 「推論部分を切り落とす/上限を付ける」案を Synthetic で実測: reasoning.max_tokens=100 を送っても推論3084で無視され、effort none と併用しても length のまま。Synthetic は上限指定も受け付けない。そもそも推論トークンは completion の枠を共用するので、受信後に切り落としても枠は戻らない。対処は経路選び（推論ゼロの経路）かモデルの low 運用が本筋。
