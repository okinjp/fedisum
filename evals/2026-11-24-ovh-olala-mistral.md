# 初回比較: OVH AI Endpoints(Olala)と Mistral(2026-11-24)

## 条件
- 素材: 合成の日本語 Misskey タイムライン 30 ノート(実在の投稿ではない)。
- プロンプト: 当時の fedisum の map / reduce システムプロンプト。temperature 0.3、max_tokens 6000。
- OVH は匿名アクセス(2 リクエスト/分/IP)。`reasoning_effort` を low / minimal / none で変えて比較。Mistral は reasoning_effort なし。

## 結果
| モデル | 設定 | map JSON | 話題 | 網羅 | 存在しない ID | map 秒 | 出力 tok | reduce JSON |
|---|---|---|---|---|---|---|---|---|
| Olala-v1.0-mini-7A1B | low | × | - | - | - | 9.5 | 3000(上限) | - |
| Olala-v1.0-mini-7A1B | minimal | ○ | 3 | 9/30 | 0 | 7.9 | 1932 | × |
| Olala-v1.0-mini-7A1B | none | 400 | - | - | - | - | - | - |
| Olala-v1.0-summarise | low | ○ | 7 | 21/30 | 0 | 21.0 | 2978 | ○ |
| Olala-v1.0-summarise | none | 400 | - | - | - | - | - | - |
| ministral-14b-latest | - | ○ | 7〜8 | 30/30 | 0 | 7.4 | 約 700〜840 | ○ |
| ministral-8b-latest | - | ○ | 7 | 30/30 | 0 | 6.5 | 718 | × |
| mistral-small-2603 | - | 429 | - | - | - | - | - | - |

## 所見
- Olala は推論で出力枠を使い、網羅が 3〜7 割にとどまる。推論オフ(none)は 400 で使えない。
- ministral-14b は網羅 100%・reduce も成功し、当時の無料枠(2 RPM)で回せた。

## 決定
- fedisum の既定 LLM を ministral-14b-latest(Mistral 無料)にした。
- 同時にプロンプトへ「絶対日付を保持」「CW ノートを notable に入れない」規則を追加し、再評価で map 30/30・reduce JSON 成功。
