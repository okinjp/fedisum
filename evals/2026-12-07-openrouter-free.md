# OpenRouter 無料モデル(2026-12-07)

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

## 他の無料モデル(2026-12-07 23:55〜2026-12-08 00:02 JST)
- 対象: `recursive/flint-v1.1:free`(推論が必須で、オフにすると 400。推論 low、max_tokens 8000)、`stealth/tinsel-alpha`(推論 max 固定、max_tokens 16000)。
- 条件: map A チャンク 0(168 ノート)を 1 件ずつ。`provider.data_collection: deny` を付けた。使った無料枠は 2 回。
- 結果:
  - Flint: 531.7 秒。推論だけで 8,000 トークンを使い切り、本文なし(finish_reason=length)。
  - Tinsel: 52.1 秒。finish_reason=length で本文なし。completion_tokens は 0 と報告された(推論は暗号化されて返り、数えられていないと推定)。短い試験(max_tokens 200)でも同じだった。
- 結論: どちらも推論を切れず、fedisum の要約には使えない。どちらもコーディング向けのモデル。Tinsel は Stealth 規約でもある。
- データの扱い(2026-12-07 確認):
  - Nemotron の `:free` は廃止。`/models/user` に出ず、呼ぶと「unavailable for free」。
  - gemma・Flint・Tinsel は data_collection=deny で通った。OpenRouter 上の分類では「学習しない」。zdr=true では 3 つとも 404 で、ZDR のものはない。
  - 今は学習する無料エンドポイントが見当たらない。アカウントの「学習オフ」設定が効いているかを実際に試す方法はない。fedisum からの要求に `provider.data_collection: "deny"` を付ければ、設定に関係なくリクエストごとに保証できる。
- **無料で残るテキストモデルは gemma-4 の 2 つだけ**。どちらも Google の共有プールにあり、混雑で 429 になる。`openrouter/free`(無料モデルへのランダムな振り分け)と `scaledown/toolcall`(ツール呼び出しの出力だけ)は対象外。
