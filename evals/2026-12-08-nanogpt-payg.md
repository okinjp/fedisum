# NanoGPT 従量課金(ZDR のプロバイダを固定)の同条件評価(2026-12-08、測定中)

事前宣言(README の運用に従う)。終わったら結果で上書きする。

- 契約: NanoGPT の従量課金。残高 $1(2026-12-08 におきが入金)。サブスクリプションはなし。
- 対象: 各モデルでプロバイダを 1 つに固定する(`provider: {only: [...], allow_fallbacks: false, zdr: true}`)。固定すると選択手数料(通常 5%)が乗る。プロバイダは、NanoGPT の providers API で `privacy.classification: zdr`(保存なし・学習なし)となっているものから、安くて地域がわかるものを選んだ。
  - `qwen/qwen3.8-27b` @ tokenwatt(US、ZDR、$0.04/$0.30 /M)。12/7 の従量比較で最安だった組み合わせ。
  - `deepseek/deepseek-v4.1-flash-1017` @ cloudflare(US、ZDR、$0.079/$0.315)。reasoning_effort は none。
  - `openai/gpt-oss-120b` @ coreweave(US、ZDR、$0.032/$0.179)。reasoning_effort は low。
  - `google/gemma-4-26b-a4b-it` @ deepinfra(US、ZDR、$0.074/$0.357)。
- 素材・採点・再試行: 12/6 と同じ(A 168+12、B 36×5、reduce は 14b の A の 16 話題で固定)。temperature 0.2、json_object、max_tokens 3000。
- 記録: 秒数、トークン、応答に付く請求額(`x_nanogpt_pricing`)、check-balance での残高の前後。
- 枠の見込み: 1 モデルあたり約 8 リクエスト、計 32 前後。費用は合計 $0.02 前後の見込み(推定)。残高が $0.5 を切ったら止める。
