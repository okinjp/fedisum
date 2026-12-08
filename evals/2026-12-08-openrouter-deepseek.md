# OpenRouter 有料 DeepSeek V4.1 Flash(Sail Research)同条件評価(2026-12-08)

状態: **宣言(2026-12-08 11:40)、未測定**

## 対象
- `deepseek/deepseek-v4.1-flash-1017`。プロバイダは Sail Research(fp4 量子化)に固定する。
- OpenRouter の /api/v1/endpoints/zdr の一覧に載っている(2026-12-08 11:00 時点)。単価は入力 $0.02、出力 $0.20(per M)。直近 1 日の稼働率は 96.5%。
- 推論はオフ(`reasoning.effort: none`)。

## 条件
- 12/6〜12/8 と同じ入力・プロンプト・採点・再試行。map A(2 チャンク)、map B(5 チャンク)、reduce。temperature 0.2、max_tokens 3000、`response_format: json_object`。
- `provider: {order:["sail-research"], allow_fallbacks:false, zdr:true, data_collection:"deny"}`。

## 費用の見込み
- 8 リクエストと再試行で $0.01 未満(推定)。キーの月上限は $1。
