# 更新の手順と注意 (UPGRADING)

fedisum を新しい版に入れ替えるときの手順と、版ごとの利用者向けの変更点です。

## 更新の手順

1. **バックアップを取る**(下記)。ダウングレードには対応していないので、戻すときはこのバックアップを使います
2. 新しいバイナリで、何が行われるかを確かめる(何も書き込みません)

   ```sh
   ./fedisum migrate -config fedisum.json -dry-run
   ```

3. `serve` / cron の `work` を止め、バイナリを入れ替えて `./fedisum migrate -config fedisum.json` を実行する
   (`serve` / `work` も起動時に同じ処理を自動で行うので、省いても構いません。明示的に実行すると結果が表示されます)
4. `serve` / `work` を起動する

### バックアップ

- **SQLite**: サーバー(`serve` と cron の `work`)を止めてから、DB ファイルと、あれば同じ場所の `-wal` / `-shm` ファイルを**まとめて**コピーします(例: `fedisum.db`、`fedisum.db-wal`、`fedisum.db-shm`)。WAL モードなので、本体だけのコピーでは直近の書き込みが欠けます。止められない場合は `sqlite3 fedisum.db ".backup backup.db"` で取ります
- **MySQL**: `mysqldump --single-transaction --routines データベース名 > backup.sql`
- **PostgreSQL**: `pg_dump -Fc データベース名 > backup.dump`
- 別の手段として `fedisum export -o backup.jsonl.gz` でも全体を書き出せます(ログイン中のセッションと凍結フラグは含まれません。詳しくは README「サーバーの引っ越し」)

戻すときは、新しい版を止めてからバックアップを元の場所に戻し(SQLite は `-wal` / `-shm` も含めて置き換え、バックアップに無かった `-wal` / `-shm` は消す)、古い版で起動します。

## スキーマの版(`fedisum migrate`)

DB の表 `schema_meta` にスキーマの版が1行で記録されます。

- 版 1 が基線(baseline)です。版の記録が無い DB(この仕組みより前のどの版で作った DB でも、空の DB でも)には、従来どおりの更新処理(列の追加、表の作成と削除、索引など)をまとめて行ったうえで版 1 を記録します
- 以降の変更は版 2、3… の順番付きの段階として追加され、DB の版より新しいものだけが一度ずつ実行されます
- DB の版がバイナリの知る版より新しい場合(新しい fedisum で更新した DB を古い fedisum で開いた場合)、起動を拒否します。バックアップから戻すか、新しい版を使ってください。ただし版の記録より前の fedisum(〜2026-12-06 のもの)はこの確認を持たないので、更新後の DB を古いバイナリで開かないでください
- 複数のプロセス(`serve` と cron の `work` など)が同時に起動しても、各段階は一度だけ実行され、版が戻ることはありません

`fedisum migrate -dry-run` の表示例(版の記録が無い DB):

```
database: fedisum.db (sqlite)
schema version: none recorded (empty, or from before schema versions)
target version: 1
baseline: yes (create or upgrade the schema to version 1)
steps: none
dry run: nothing written
```

- `schema version` が DB の現在の版、`target version` がこのバイナリの版です
- `baseline: yes` なら基線の処理が、`steps:` に並んだ段階が、この順に実行されます
- DB ファイルが無い場合は「作成される」とだけ表示し、ファイルを作りません
- DB の版のほうが新しい場合はエラーを表示して終了コード 1 になります
- `fedisum check` は設定の検証専用で DB を開かないので、このバイナリの版だけを表示します(DB の版は `migrate -dry-run` で見ます)

PHP 版も同じ `schema_meta` 表と版番号を共有する方針です(同じ番号は両方で同じ変更を意味します)。

## v0.2.0 までの利用者向けの変更点

2026-12-05 時点の版(`1a75ece`)から更新する場合に、利用者と運営者が気づく変更です。DB はそのまま上がります(既存アカウントは Misskey の読み取りのまま、既存のまとめもそのまま読めます)。

- **まとめページはすべて持ち主のログインが必要**になりました。秘密 URL を知っていても、持ち主本人としてログインしていなければ表示されません。以前に他の人へ配ったまとめのリンクは、その人には 401(ログインを求める画面)になります
- **利用者への完了通知には bot の設定が必要**になりました。アプリ通知(`notifications/create`)は廃止し、MiAuth で求める権限は読み取りだけになりました。bot が無い構成では完了も遅延も通知されないので、まとめは Web で見てもらう形になります(README「権限」)
- 更新後、**再ログインを求められる場合があります**。ブラウザに残っているログイン(クッキー)のセッションが期限切れ・削除済みのときや、更新に合わせて `FEDISUM_SECRET` を入れ替えたときなどです。もう一度ログインすれば元のアカウントのまま使えます
- **組み込み利用者向け(Go から `internal/store` を使っている場合)**: `Store.DB` の型が `*sql.DB` から方言を知るラッパ `*store.DB` に変わりました(コンパイル時の破壊的変更)。`Store` は `store.Open` / `store.OpenDB` で作ってください。生の `*sql.DB` は `Store.DB.SQLDB()` で取れます(その経路の SQL は方言の書き換えを通りません)。PostgreSQL 方言も `store.OpenDB` で使えます(ドライバは同梱しません)
- **Mastodon の読み取りに対応**しました(ホームタイムラインの取得と要約。DB の `accounts.api` で振り分け、既存アカウントは `misskey`)。Web からの Mastodon ログイン(OAuth)はまだありません
