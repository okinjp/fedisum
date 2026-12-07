# さくらのAI Engine 同条件評価(2026-12-08)

状態: **測定前の宣言**(結果は測定後に追記)

## 対象
- `preview/DeepSeek-V4.1-Flash-1017`(主、推論オフを試す)
- `gpt-oss-120b`(reasoning low、参考)

## 条件
- 12/6・12/7・12/8(Synthetic、NanoGPT)と同じ入力・プロンプト・採点・再試行。map A(2 チャンク)、map B(5 チャンク)、reduce(16 話題固定)。temperature 0.2、max_tokens 3000、`response_format: json_object`。
- エンドポイント `https://api.ai.sakura.ad.jp/v1/chat/completions`。

## 枠の見込み
- 無料枠はチャット補完の全モデル合算で月 3,000 リクエスト。1 モデル 8 リクエスト+再試行・確認で、合計 30 リクエスト以内(推定)。ユーザーは別用途でも同じ枠を使っている。

## データの扱い
- 公式マニュアル:チャット補完の入出力は保存せず、学習にも使わない。国内 DC。preview モデルは予告なく終了・変更あり、SLA なし。
