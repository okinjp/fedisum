# 週次モデル棚卸し 2026-12-21

初回の週次棚卸し（基準スナップショットは 2026-12-18）。プローブは jasmine 上で本番チェーン全 9 プロバイダにテンプレート素材の map プローブを 1 発ずつ当てた。

## プローブ結果（2026-12-18 → 2026-12-21）

- 全 9 プロバイダ status 200、応答モデル名は設定と一致、モデル消滅なし、JSON 成否は全て ok、finish は全て stop。
- 唯一の差分: syn-ds の reasoning_tokens 223 → 203（大きな増加ではなく、わずかに減少）。他プロバイダの推論トークンは前回と同じ（DeepSeek 系の他経路は 0 のまま）。
- 結論: 挙動の劣化なし。組み替えは行わない。

## 前週の組み替え（2026-12-18 stage split）の効果測定

対象期間の本番ログ（コンテナ再作成後の 2026-12-18 13:25 〜 2026-12-21 10:36、docker logs --since 168h で取得できた範囲）:

- daily run は 15 件キューされ、15 件全てが `run llm usage` を出して完了。run 単位の失敗は 0 件（2026-12-18 当日は 4 件失敗して redaily が必要だった状態からは回復）。
- truncation: syn-ds の map chunk で「reply truncated → split」が 7 件（5 run）発生したが、いずれも分割再試行で回収され、その run の chunks_failed は 0。
- chunks_failed=1 の run が 3 件（map chunk dropped: no valid JSON が各 1 chunk）。run 自体は完了し、要約は届いている。落落ちた chunk のプロバイダはログに記録されていない。
- リクエスト単位の失敗は syn-ds に集中（大きな run で 1〜2 件）。他プロバイダ（ng-ds、ch-gemma、ng-ds-reduce）は失敗 0。
- 使用プロバイダは syn-ds（map head）、ng-ds、ch-gemma、ng-ds-reduce（reduce head）の 4 つに限られ、残りは予備として未使用。これは門付きチェーンの想定どおり。
- WARN は上記のほか Misskey API 530（bot poll、2026-12-19 00:00）が 1 件のみで、LLM 経路とは無関係。

## 所見

- stage split の狙い（reduce を ng-ds-reduce に固定し、syn-ds は map 専用）は安定稼働している。run 失敗ゼロが続いているため、現構成を維持する。
- syn-ds の truncation split と chunk dropped は残っているが、どちらも既存の fallback で吸収できている範囲。悪化したら map head の交代（実測済み候補は ng-ds / or-ds 系）を検討する。
- 次回棚卸し（2026-12-28 目安）で、chunks_failed の有無と syn-ds の推論トークンの推移を前週比較する。
