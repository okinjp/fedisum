# mistral-14b の本番チェーンからの除去 2026-12-28

決定（2026-12-21、おき）: Mistral 無料 API は 2027-01-01 から 402 になるため、先回りして外す。mistral-14b はチェーン最後尾の無料控えで、実使用はなかった（週次棚卸しのプローブでは 200 で応答していた）。

## 実施内容（2026-12-28、jasmine 本番）

- 設定 `/opt/fedisum/config/fedisum.json` のバックアップ `bk_fedisum.json.pre-mistral-removal-20261228` を取った。
- providers 配列から name が `mistral-14b` の要素を 1 件だけ削除（9 → 8）。他の要素・順序・フィールドは変更なし（バックアップとの比較で確認済み）。JSON として妥当なことを再読み込みで確認。
- `docker restart fedisum-fedisum-1` 後、起動ログで llm chain 行を確認: `providers=8`、`map_head=syn-ds`、`reduce_head=ng-ds-reduce`（いずれも従来どおり）。エラーなし、正常起動。

## 所見

- 除去後の 8 プロバイダ構成の挙動は次回週次棚卸し（2027-01-05 目安）で前週比較する。
