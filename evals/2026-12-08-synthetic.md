# Synthetic(synthetic.new)Go プランの同条件評価(2026-12-08、測定中)

事前宣言(README の運用に従う)。終わったら結果で上書きする。

- 契約: Synthetic Go($9/月、2026-12-08 におきが契約)。週ごとのクレジット枠で、2% が 202 分ごとに回復する。別に「5 時間あたり 500 requests」の上限がある(/v2/quotas で確認)。週の額は % でしか出ない。
- 対象と推論の設定:
  - `hf:openai/gpt-oss-120b` は reasoning_effort low(てんぷろんの問い「gpt-oss を low で」に対応)。
  - `hf:Qwen/Qwen3.8-27B` は low。none の選択肢がないため。
  - `hf:deepseek-ai/DeepSeek-V4.1-Flash-1017` は none。
  - `infinite:small:vision`(DeepSeek V4.1 Flash の無料・低速版、stream 必須)は none。
- 素材と採点: 12/6 と同じ。A(168+12)、B(36×5)、reduce(14b の A の map 結果 16 話題)。temperature 0.2、json_object、max_tokens 3000。再試行の規則も 12/6 と同じ。
- 記録: 秒数、トークン、推論トークン、/v2/quotas の percentRemaining を前後で取る。
- 枠の見込み: 1 モデルあたり約 8 リクエスト、計 32 前後で、5 時間枠 500 の範囲内。トークン単価で換算すると合計 $0.1 未満(推定)。週枠の何 % になるかを実測する。
- データの扱い: 規約 3.4 で学習・ベンチマークに使わない。API の入出力は保存しない(プライバシーポリシー)。推論は US / FI の自社 GPU で行う。
