# DeepSeek の推論の効き方・経路比較（2026-12-18、てんぷろん）

同じ reduce 入力（40 話題、本番プロンプト、max_tokens 6000）での実測。

## Synthetic 1214 経路: 推論を切るノブは無い
| 送り方 | finish | 秒 | completion | reasoning | JSON |
|---|---|---|---|---|---|
| A reasoning_effort=none（現本番） | **length** | 51.0 | 6000 | 5415 | × |
| B フィールドなし | stop | 46.9 | 5633 | 4625 | ○ |
| C reasoning={effort:none}（extra_body） | stop | 33.8 | 4373 | 3365 | ○ |
| D chat_template_kwargs enable_thinking=false | stop | 42.8 | 5357 | 4438 | ○ |
| E 全部 | stop | 39.8 | 4383 | 3505 | ○ |

- どの形でも推論は消えない。最良の C でも completion の 77% が推論。A が最悪で、本番の失敗（6000 でも length）をそのまま再現した。
- 12/8 の 1017 バックエンドでは reasoning_effort none で推論 0 だった。1214 の提供形が変わり、推論オフの契約が崩れている。

## 同じモデル、別経路（本番の送信形そのまま）
| 経路 | finish | 秒 | completion | reasoning | JSON |
|---|---|---|---|---|---|
| ng-ds（NanoGPT→Cloudflare） | stop | 24.6 | **603** | **0** | ○ 10話題 |
| or-ds（OpenRouter→Sail） | stop | 5.5 | **791** | **0** | ○ 10話題 |
| syn-oss（gpt-oss-120b low、Synthetic） | stop | 16.4 | 1399 | — | ○ 10話題 |

- モデル自体は健全。壊れているのは Synthetic の DeepSeek 提供形だけ。
- reduce は 1 ラン 1 回（入力を 1 つに詰める設計）なので、ng-ds を reduce の頭にしても消費は 1 回 ~800 出力トークン級。使い切り枠でも長く持つ計算。
- map は Synthetic でも動く（切れたら分割で吸収）が、推論分だけ枠を余計に食う。C 形（reasoning_effort を送らず extra_body の reasoning.effort=none）に変えると map の無駄も減る（A→C で推論 5415→3365）。
