# OpenRouter `:free` の gemma-4(2026-12-07、打ち切り)

## 条件
- 12/6 と同じ map A・B と reduce の入力、同じ送信設定(temperature 0.2、json_object、max_tokens 3000、`reasoning: {enabled: false}`)。
- 鍵: 無料専用キー(利用上限 $0)、アカウントは $10 購入済みで 1000 回/日の枠。
- 429 は待ってから再試行(15〜90 秒の間隔)。
- 対象: `google/gemma-4-26b-a4b-it:free`、`google/gemma-4-31b-it:free`(どちらも提供は Google AI Studio だけ)。

## 結果
- 2026-12-07 23:26〜23:46 JST の 20 分で、26b の map A チャンク 0 に 24 回送信し、**成功は 1 回だけ**(23 回は 429「temporarily rate-limited upstream」)。予定の 16 件のうち 1 件で打ち切り、31b は未送信。
- 成功した 1 件(168 ノート): 24.4 秒、入力 7,005 / 出力 1,101 トークン、推論 0。
  - **json_object を指定したのに `{"topics": [...]}` ではなく配列をそのまま返した**。本番の解釈(採点関数)では JSON 無効になる。
  - 配列として読むと、話題は 5、網羅 164/168(98%)、存在しない番号は 0。最後の話題に 100 件以上を詰め込む「その他」型で、Workers AI の gemma(10 話題)よりさらに粗い。

## 結論
- **今夜の時点では控えとしても当てにできない**。混む時間帯の共有プールでは 1 時間に数件しか通らない見込み(推定)。Groq が 429 で止まる時間と重なればなおさら。
- 使うなら、配列だけの応答も受け付けるようにし、429 で長く待つ前提が必要。gemma の無料の控えとしては Workers AI のほうが安定している。
- 別の時間帯(UTC の朝など)に少数の再測をする価値はある。

## 進行中: 他の無料モデル(2026-12-07 23:55 JST〜、測定中)
- 対象: `recursive/flint-v1.1:free`(推論が必須。推論 low、max_tokens 8000)、`stealth/tinsel-alpha`(推論 max で固定。max_tokens 16000)。
- 条件: map A のチャンク 0(168 ノート)を 1 件ずつ送る。`provider.data_collection: deny` を付ける。
- 枠の見込み: OpenRouter の無料枠を各数回、合計 10 回以内。課金はなし(キーの上限 $0)。
- データの扱い(2026-12-07 確認):
  - Nemotron の `:free` は `/models/user` に出ない。呼ぶと「unavailable for free」になる。
  - 上記 2 つと gemma は data_collection=deny で通る。zdr=true ではどれも 404 になり、どれも ZDR ではない。
  - Tinsel は Stealth 規約の対象。提供元は匿名で、保存される可能性がある。OpenRouter に利用許諾を与える。
