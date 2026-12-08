# OpenRouter 有料 DeepSeek V4.1 Flash(Sail Research)同条件評価(2026-12-08)

状態: **測定済み(2026-12-08 11:50)**

## 対象
- `deepseek/deepseek-v4.1-flash-1017`。プロバイダは Sail Research(fp4 量子化)に固定する。
- OpenRouter の /api/v1/endpoints/zdr の一覧に載っている(2026-12-08 11:00 時点)。単価は入力 $0.02、出力 $0.20(per M)。直近 1 日の稼働率は 96.5%。
- 推論はオフ(`reasoning.effort: none`)。

## 条件
- 12/6〜12/8 と同じ入力・プロンプト・採点・再試行。map A(2 チャンク)、map B(5 チャンク)、reduce。temperature 0.2、max_tokens 3000、`response_format: json_object`。
- `provider: {order:["sail-research"], allow_fallbacks:false, zdr:true, data_collection:"deny"}`。

## 費用の見込み
- 8 リクエストと再試行で $0.01 未満(推定)。キーの月上限は $1。

## 結果(2026-12-08 11:45〜11:50、推論オフ)
| 項目 | 値 |
|---|---|
| JSON | 8/8(map A は 3 回走らせて 6/6) |
| 網羅 A | 86% → 100% → 100%(3 回) |
| 網羅 B | 99% |
| reduce 採用 | 15/16 |
| 秒/応答 | 約 4〜5 |
| 実費(usage.cost) | 全体で $0.00125 |
| 1000 ノート/回(A+reduce、推定) | $0.0023〜0.0028 |
| $12/月・1日1回で(推定) | 約 140〜170 人 |

- 応答はすべて Sail Research から返った(フォールバックなし)。
- 1 回目の map A は 180 件中 26 件が抜けた。2・3 回目は 100% だった。fp4 量子化による揺れかどうかは不明。
- 同じモデルを NanoGPT 経由(Cloudflare、$0.0087/1000 ノート)で測った品質とほぼ同じで、費用は約 3 分の 1(推定)。
- OpenRouter のクレジット購入手数料は試算に含めていない。
- 生データ:作業環境 work/eval/2026-12-08-or-deepseek/。
