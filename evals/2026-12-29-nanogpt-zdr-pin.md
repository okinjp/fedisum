# NanoGPT の ZDR 提供条件の変化で daily 全滅→復旧（2026-12-29、てんぷろん）

## 何が起きたか
- 朝の daily run が全員分 reducing で失敗。ng-ds / ng-ds-reduce（NanoGPT）が全リクエスト 400。
- 応答本文: "None of your allowed providers can serve model deepseek/deepseek-v4.1-flash-1017 with Zero Data Retention (ZDR)" — `only: [cloudflare]` 固定＋ZDR の組み合わせを出せる提供元が NanoGPT 側から消えた。
- 固定を外せば ZDR のまま応答することは実測で確認（別提供元が ZDR で出すようになっていた）。
- 12/28 の週次プローブでは正常だったので、変化は 12/28〜12/29 の間の出来事。

## 手当て（本番反映済み）
- バックアップ `bk_fedisum.json.pre-ngpin-20261229` の上で、ng-ds / ng-ds-reduce の extra_body.provider から `only` だけを削除（`zdr: true` と `allow_fallbacks: false` は維持）。再起動しチェーン確認済み。
- 失敗した daily 5件を `fedisum redaily` で再送し、全件完了（failed=0、chunks_failed=0）を確認。

## 残った所見
- 400 のような「設定・提供条件クラス」の恒常エラーは長期停止の対象外のため、reduce の頭で失敗がループし、頭が死んだまま朝の run が全滅した。12/18 の設計レビューで未決だった「404 等を長期停止に含めるか」と同じ穴。コード側の論点として残す。
- 週次プローブは提供条件の変化も拾える（今回は発生が週の途中だった）。プローブの間隔より速い変化には、本番 run の失敗検知が要る。
