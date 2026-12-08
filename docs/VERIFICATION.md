# 検証記録 (2026-12-06)

> **2026-12-08: passive モードは廃止した。** 以下の passive 確認は当時の記録として残す。Cheripia の `followingVisibility` 未強制の指摘はそのまま有効。
README 未実装節の残検証2件を手元で進めた記録。実装コードの
変更はなし。見つかった問題は修正候補として記録する。

## 1. passive 実サーバー確認 (みおきー mi.okin-jp.net、Cheripia)

てんぷろんのアカウントで読むだけの確認を行った。

### 確認できたこと

- `users/following` (自分): 200、フォロー一覧が取れる。
  エントリの形は実装の `Following` 型どおり。
- `users/notes` のページング: limit 5 で3ページ、untilId で
  続きが取れ、新しい順・重なりなし。`allowPartial: false` と
  sinceDate/untilDate の組み合わせも受理される。短いページが
  最終ページ、という実装の前提と合う。
- `mute/list` / `blocking/list` / `renote-mute/list` /
  `channels/mute/list`: すべて 200 で応答する (このアカウント
  では全部空リスト)。renote-mute と channels/mute の
  エンドポイントが Cheripia に存在することを確認。

### 想定と違ったこと: followingVisibility が効いていない

実装は「フォロー一覧を隠しているユーザーに対して
`users/following` が FORBIDDEN を返す」前提で、passive では
その場合に丁寧に断る (`IsForbidden` → refuse)。

実サーバーでは、followingVisibility が `private` / `followers`
のローカルユーザーに対しても、フォローしていない認証済み
アカウントから `users/following` が 200 で一覧を返した
(複数ユーザーで確認)。リモートユーザーでも同様。

- fedisum 側の不具合ではない。サーバー (Cheripia) が
  followingVisibility をこのエンドポイントで強制していない。
- 影響: passive の「フォロー一覧が公開されていないため
  作れません」の断りは、このサーバーでは発動せず、一覧が
  取れてまとめが作れる。プライバシー設定を期待した利用者に
  とっては、サーバー側の挙動として注意が要る。
- 他の Misskey 系サーバーでは FORBIDDEN が返る可能性がある
  ため、実装側の分岐はそのまま残すのが正しい。

### 手元で確認できなかったこと

- リモート依頼者のカバー率 (bot アカウントと他人の依頼が要る)。
- リノートミュート・チャンネルミュートの実際の反映
  (このアカウントにミュートが無いため、リスト取得の疎通まで)。
  反映ロジック自体は既存テストで確認済み。
- users/notes の打ち切り (期間内に大量のノートがある
  フォロー先での上限到達挙動)。

## 2. MySQL 実 DB 確認

MariaDB 11.4.12 と MySQL 8.4.13 の両方をローカルに用意し、
検証用モジュール (go-sql-driver/mysql、fedisum を replace 参照)
で store の主要操作を回した。両サーバーとも 247 PASS / 4 FAIL
で、PASS/FAIL の集合は完全一致。

### 確認できたこと

- スキーマ作成 (Migrate 冪等、旧スキーマからの ALTER 群、
  backfill)、アカウント・run の CRUD、quota、リース、
  Advance/Fail/Finish、notes/chunks/followees、ClaimDM/
  ClaimNotice の一回性、Cleanup/Expire/Delete。
- freeze (SetMaintenance、凍結中の作成拒否、ClaimMention の
  INSERT ... SELECT FROM DUAL ... ON DUPLICATE KEY UPDATE)。
- export/import (CONSISTENT SNAPSHOT、複数バッチ INSERT、
  スナップショットの分離も別接続で確認、MySQL→SQLite import)。
- rekey (207アカウント混在、バッチ跨ぎ、読めない値の残留、
  再実行で rewrote 0)。
- 競合の正常系 (ClaimDueRun / ClaimMention / UpdateLLMState /
  PutNotes の直列化)。日本語・絵文字は utf8mb4 で問題なし。

### 見つかった問題 (修正候補)

1. **CreateRunOnce のデッドロック (Error 1213)**: 同一
   オーナーで run 作成が重なると、勝者以外がデッドロックで
   失敗し、既存 run を返す救済に乗らない。原因は冒頭の掃除
   `DELETE FROM run_quota WHERE created_ms < ?` が索引なしで
   全行ロックすること。対処候補: 1213/1205 でリトライ、
   掃除の分離、created_ms への索引追加。
2. **同時 Migrate の索引作成競合 (Error 1061)**: 空 DB に
   複数プロセスが同時に Migrate すると Duplicate key name で
   片方が起動失敗する。1061 を無視するのが素直。
3. **TEXT 列の 64KB 上限**: result_json 等の TEXT 列は
   65,536 バイトで Error 1406。max_notes 2000 件規模の
   result_json や暗号化 filters_json は超え得る。
   TEXT → MEDIUMTEXT 化が両対応のまま直せる候補
   (SQLite では affinity が同じ)。
4. **文字コードは DB 作成側に委ねられている**: DDL に
   CHARACTER SET 指定がなく、latin1 の DB では日本語が
   Error 1366。「DB は utf8mb4 で作ること」の明示が要る。
5. **照合順序 _ci では ID 比較が大小を区別しない**:
   public_id 等の推測空間が少し狭まる。utf8mb4_bin なら
   SQLite と同じバイト比較 (ユーザー名の大小無視はコード側で
   処理済みのため壊れない)。
6. **DSN に clientFoundRows=true を付けると ClaimMention が
   壊れる** (RowsAffected 依存)。DSN 要件として明示が要る。
7. VALUES() 非推奨警告 (MySQL 8.4、動作はする)。非 UTF-8 行を
   含む SQLite 発 export の MySQL import は失敗して正しく
   ロールバックする。

### 確認できなかったこと

- MySQL 5.7 / MariaDB 10.x 等の旧版、Galera 等のクラスタ。
- fedisum バイナリ自体を MySQL で動かす確認 (ドライバ非同梱の
  ため store レベルで再現。CLI 配線は未実行)。
- 負荷・性能面、非 strict な sql_mode での挙動。

## まとめ

- passive: エンドポイント疎通とページングは前提どおり。
  followingVisibility の強制はこのサーバーでは効いておらず、
  passive の断り文は発動しない (サーバー側の挙動)。
- MySQL: 主要操作は MariaDB/MySQL 両方でそのまま動く。
  修正候補はデッドロック・同時 Migrate・TEXT 64KB の3件、
  埋め込み側への明示事項は文字コード・照合順序・DSN の3件。
