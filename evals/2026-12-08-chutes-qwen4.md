# Chutes Qwen4-35B-A3B-TEE 同条件評価(2026-12-08)

状態: **測定前の宣言**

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
