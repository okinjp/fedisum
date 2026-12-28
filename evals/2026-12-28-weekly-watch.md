# 週次モデル棚卸し 2026-12-28

2回目の週次棚卸し（前回スナップショットは 2026-12-21）。プローブは jasmine 上で本番チェーン全 9 プロバイダにテンプレート素材の map プローブを 1 発ずつ当てた。

## プローブ結果（2026-12-21 → 2026-12-28）

- 全 9 プロバイダ status 200、応答モデル名は設定と一致、モデル消滅なし、JSON 成否は全て ok、finish は全て stop。
- 唯一の差分: syn-ds の reasoning_tokens 203 → 234（+31、約15%増）。前週の 223 → 203 と同じ 200 台の範囲で、2026-12-18 に見た数千トークン規模の暴走とは桁が違う。他プロバイダの推論トークンは前回と同じ（DeepSeek 系の他経路は 0 のまま）。
- 結論: 挙動の劣化なし。組み替えは行わない。

## 本番ログ（直近168時間、2026-12-21 22:03 〜 2026-12-28 09:02 JST）

- `run llm usage` を出した run は 42 件、level=ERROR は 0 件、run 単位の失敗は 0 件。
- truncation: syn-ds の map chunk で「reply truncated → split」が 21 件（17 run）発生し、いずれも分割再試行で回収された。run あたり 0.5 件で、前回測定（7 件 / 15 run、約0.47 件/run）とほぼ横ばい。
- chunks_failed は合計 1（2026-12-28 08:01 の run で map chunk dropped: no valid JSON が 1 chunk）。前回測定の 3 run から減っている。run 自体は完了し要約は届いている。
- リクエスト単位では 301 件中 23 件が失敗し、そのうち 21 件が syn-ds に集中（ng-ds が 2 件、ch-gemma と ng-ds-reduce は 0 件）。いずれも fallback で吸収され run は完了している。前週と同じ偏り方で、悪化ではない。
- 使用プロバイダは syn-ds（map head）、ng-ds、ch-gemma、ng-ds-reduce（reduce head）の 4 つに限られ、残りは予備として未使用。チェーン読み込みは providers=9、map_head=syn-ds / reduce_head=ng-ds-reduce を確認。門付きチェーンの想定どおり。
- WARN の残りは Misskey API 502 の bot poll が 6 件で、LLM 経路とは無関係。

## 所見

- stage split 構成（map 頭 syn-ds、reduce 頭 ng-ds-reduce）は2週連続で run 失敗ゼロ。現構成を維持する。
- syn-ds の truncation split とリクエスト失敗の集中は残るが、頻度は前週と同水準で、どちらも既存の fallback で吸収できている範囲。悪化したら map head の交代（実測済み候補は ng-ds / or-ds 系）を検討する。
- mistral-14b は今回のプローブでも 200 で応答したが未使用のまま。チェーンからの除去は本日 2026-12-28 11:36 の別ジョブ（fedisum-mistral-removal-20261228）で扱うため、この棚卸しでは変更していない。除去後の 8 プロバイダ構成は次回棚卸し（2027-01-05 目安）で前週比較する。
- 次回は syn-ds の推論トークン（200 台で推移するか）と chunks_failed の有無を引き続き前週比較する。
