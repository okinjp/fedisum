# gpt-oss で map、DeepSeek で reduce(2026-12-08)

状態: **事前宣言**(2026-12-08 12:16 JST)。結果はこの下に追記する。

## 目的
急増時の節約案として、map を gpt-oss-120b(Synthetic の枠消費は DeepSeek の約 1/5、単発の観測)に、reduce を DeepSeek V4.1 Flash にした場合の質を確かめる。[proposals/2026-12-08-provider-chain-config.md](../proposals/2026-12-08-provider-chain-config.md) の置かれた問い(2026-12-08 12:03、おき)。

## 条件
- map の出力は新しく測らず、[2026-12-08 Synthetic 評価](2026-12-08-synthetic.md) の生の応答を流用する(gpt-oss-120b low と DeepSeek Flash none、A と B)。
- reduce の入力は fedisum の Engine.Reduce と同じ作り方にする。チャンク順に並べ、weight の大きい順、同じなら件数の多い順。番号 i を振り、ref は note_id に戻す。入力枠(12000 tok)に収まる見込みなので、切り詰めはしない。
- reduce: Synthetic `hf:deepseek-ai/DeepSeek-V4.1-Flash-1017`、reasoning_effort none、temperature 0.2、json_object、max_tokens 3000、プロンプトは 12/6 と同じ。
- 組み合わせは 4 通り(oss-A、oss-B、ds-A、ds-B)。それぞれ 2 回試す。ds-* は同じモデルだけで map から reduce まで回した場合の比較用。
- 採点: JSON の有効性、出力した話題の数、入力話題の採用率(from)、from の不正、reduce 後に残ったノートの割合(採用された入力話題の note_ids ÷ map で拾えたノート数)。

## 枠の見込み
- 8 リクエスト。DeepSeek reduce 1 回で週枠の約 0.01%(12/8 の観測から推定)、合計 0.1% 未満。
