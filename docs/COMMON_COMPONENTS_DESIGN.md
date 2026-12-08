# LTL both とグループの共通コンポーネント設計メモ

2026-12-08 検討。土台は main（`2550b91`）。
おき指示（2026-12-08）「グループの設計も進めて
共通コンポーネントから実装をすすめようか」を受けて、
`docs/LTL_DESIGN.md`（both 合体）と
`docs/GROUP_DESIGN.md`（複数アカウント統合）の
共通部品を切り出し、実装順序を決めるためのメモ。
実装はまだ入っていない。

結論を先に書く。**both とグループは、取得元
（ソース）が複数ある run として同じ骨格で書ける。**
違いはソースの作り方だけである。

- both: 同じアカウントから HTL と LTL の2ソース。
- グループ: 複数アカウントから各 HTL の N ソース。
- 現行 HTL 単体・LTL 単体: ソース1つの特殊形。

なので共通部品は「複数ソース run」の基盤として
先に作り、LTL 単体はその N=1、both は N=2、
グループは N=アカウント数として乗せる。
どちらが先に実装されても、もう片方は
ソース生成と UI を足すだけになる。

## 1. 共通コンポーネント一覧

| # | 部品 | both での姿 | グループでの姿 | 置き場所（案） |
|---|---|---|---|---|
| C1 | ソース抽象と生成 | 1アカウント×{htl,ltl} | Nアカウント×htl | `internal/pipeline/source.go` |
| C2 | 複数ソース取得の状態機械 | HTL→LTL 直列 | アカウント順に直列 | `internal/pipeline/pipeline.go` |
| C3 | `run_sources`（cursor・状態・統計） | 2行 | N行 | `internal/store` |
| C4 | ノートの同一性と帰属 | 取得元 kind | 取得元アカウント | `internal/norm`＋`run_notes` |
| C5 | 正規URI重複除去 | HTL∩LTL | アカウント横断 | `internal/norm` |
| C6 | screening のソース別適用 | 対象ごと | アカウントごと | `internal/pipeline`＋`internal/norm` |
| C7 | 配分（最低保証＋新しい順、会話単位） | 各1000＋残り | 各保証＋残り | `internal/pipeline/allocate.go`（新規） |
| C8 | 時間バケット間引き | 採用決定 | 同じ部品を当てる | `internal/pipeline/allocate.go` |
| C9 | quota weight・先行確保・返却・予約 | both=2、daily both 予約 | 重み付け | `internal/store/runs.go` |
| C10 | 部分成功と警告表示 | 片対象失敗 | 1アカウント失効 | `internal/pipeline`＋`internal/web` |
| C11 | 対象・帰属の表示と統計 | 対象行・対象別件数 | アカウント別件数 | `internal/web`＋result_json |
| C12 | 設定保存 | `daily_target` 等 | グループ設定・daily 時刻 | `settings_json`／`groups` 表 |

以下、各部品の形を決める。数値の既定は
LTL 設計で決まったものを土台にし、グループ側の
未決は第4節で揃える案を出す。

## 2. 部品ごとの設計

### C1. ソース抽象と生成

現行は `htlSource` が Reader を1つ持ち、
`source()` がアカウントとトークンから組み立てる。
これを次の形に一般化する。

```go
// pipeline 内部の型。web / bot には出さない。
type sourceSpec struct {
    Key       string // run 内で一意。"htl" / "ltl" / "acc:<account_id>"
    AccountID string
    Kind      string // "htl" | "ltl"
    Label     string // 表示用。"ホーム" / "ローカル" / "@user@host"
    Reader    fedi.Reader
    CacheHost string // author_cache のホスト
    Guarantee int    // 配分の最低保証（会話単位）
    FetchCap  int    // 取得上限（生件数）
}
```

- run の開始時に、対象種別とグループ所属から
  `[]sourceSpec` を作る生成関数を1箇所に置く
  （`pipeline/sources.go` 新規、または `source.go` 内）。
  both は同一アカウントで Kind 違いの2件、
  グループはメンバーごとに Kind=htl の N 件、
  単体は1件。
- `fedi.Reader` は LTL 設計の推奨通り種別引数化する。
  `Home(ctx, cursor)` を `Timeline(ctx, kind, cursor)`
  に一般化し、kind は `htl` / `ltl`。
  グループは htl だけ使うので、Reader の拡張は
  LTL 側の都合で決めてよい。
- トークンはソースごとに解決する。グループでは
  アカウントごとに `BestToken` を引き、失効して
  いるアカウントは生成時点で「失敗ソース」として
  記録する（C10 の部分成功に繋げる）。
  both では同一トークンを2ソースで共有する。
- メンション取得はソースとは別に扱う。
  決定済みの別枠表示（LTL 設計第5節）に合わせ、
  メンションはアカウントごとに取得して別枠に出す。
  both では1アカウント分、グループでは
  アカウント別に分けて表示する（上限は第4節）。

### C2. 複数ソース取得の状態機械

現行の状態機械は
`queued → fetching → mentions → screening → …`
で、fetching は1ページずつ進んで cursor を
`runs` の単一列に保存する。複数ソースでは
fetching の中身だけを変える。

- fetching 状態では、`run_sources` のうち
  未完了の先頭ソースを1ページ進める。
  ソースが期間開始・上限・フィード末尾に
  達したらそのソースを完了にし、次ソースへ移る。
  全ソース完了で mentions へ進む。
- ページ間隔（PageDelay）と lease の仕組みは
  現行のまま。1ステップ1ページなので、
  中断・再開・並行ワーカーの前提は崩れない。
- 期間切り `[since, until)` は全ソースに同じものを
  当てる。打ち切り（truncated）と feed_short は
  ソースごとに記録する。
- 取得上限はソースごとに `FetchCap`
  （既定 `max_notes` 2000、生件数）。
  深さをソースごとに守る LTL 設計・グループ設計
  共通の方針そのまま。
- 並行取得は入れない。直列で N×取得時間になる
  代償は、取得ゲート設計とセットで後から扱う
  （両設計で後回し決定済み）。

### C3. `run_sources` スキーマ

取得元ごとの状態を表に持つ。列は両設計の
要求の和集合にする。

```
run_sources(
  run_id      VARCHAR(32) NOT NULL,
  source_key  VARCHAR(64) NOT NULL,  -- C1 の Key
  account_id  VARCHAR(32) NOT NULL,
  kind        VARCHAR(8)  NOT NULL,  -- htl / ltl
  state       VARCHAR(16) NOT NULL,  -- pending / fetching / done / failed
  cursor      VARCHAR(64),
  fetched     INT NOT NULL DEFAULT 0,
  truncated   SMALLINT NOT NULL DEFAULT 0,
  feed_short  SMALLINT NOT NULL DEFAULT 0,
  feed_from_ms BIGINT,
  error       {text},
  PRIMARY KEY (run_id, source_key)
)
```

- 単体 run でも1行作る。N=1 を特殊扱いしない方が、
  状態機械と統計のコードが1本になる。
  既存 run（版5より前）は行が無くてよく、
  表示側は行が無ければ従来表示に落とす。
- `runs` の単一 cursor 列は、移行後は使わない
  （列は残してよい。消すと版上げ下げの互換が
  重くなる）。feed_short も `run_sources` 側が
  引き継ぎ、`runs.feed_short` は単体互換の
  要約として残すか、表示を result_json 経由に
  寄せて使わなくする。
- export / import は `run_sources` を含める。
  旧 export の import では行なしで読む。

### C4. ノートの同一性と帰属

グループ設計の懸念は、`run_notes` の主キー
`(run_id, note_id, kind)` が別サーバーの
ID 衝突に耐えないこと。both は同一サーバー
なので衝突しないが、部品は共通にする。

- `run_notes` に `source_key` 列を足し、主キーを
  `(run_id, source_key, note_id, kind)` にする。
  主キーの再構築は SQLite / MySQL / PostgreSQL で
  手順が違うため、版5の移行で表を作り直す
  （行数は run の保持期間分に限られる）。
  代替案として note_id に source_key を前置する
  複合キー化（グループ設計の案）もあるが、
  列として持つ方が統計と絞り込みが素直なので、
  列追加を推奨する。
- `NormNote` に帰属を足す。
  `Sources []string`（source_key の一覧。
  重複除去で合流したら複数になる）と、
  正規URI `URI string`（Misskey note.uri /
  Mastodon uri。無い場合は空）。
  どちらも norm_json の中なので、列追加は
  `run_notes.source_key` だけで済む。
- 表示フィルター（取得元で絞る）は後から足せる。
  当面の表示は C11 の統計と注記だけ。

### C5. 正規URI重複除去

- 取得後・screening 前に、`URI` が同じノートを
  1件に合流する。帰属 `Sources` は和集合、
  本文・時刻は先に取得した方を残す
  （同一投稿なので差は renote 時刻程度。
  タイムライン入り時刻は新しい方を残す）。
- `URI` が空のノートは、同一ソース内では
  サーバー内IDで代替し、ソースを跨いでは
  合流しない（別サーバーの同IDを誤って
  消さないため）。
- 返信連鎖の畳み込み（`norm.MergeThreads`）は
  重複除去の後、screening の最後で現行通り行う。
  順序は LTL 設計の決定通り
  取得 → 重複除去 → screening → 畳み込み →
  配分・間引き。
- 置き場所は `internal/norm` に純粋関数として置く
  （`DedupByURI(notes) (kept, merged int)`）。
  統計の「重複 N件を除く」は merged を使う。

### C6. screening のソース別適用

- `norm.Decide` 自体は出所を問わない。
  ソース別に違うのは、著者照会（#nobot）の
  キャッシュホストと、ミュート・フィルターの
  適用である。
- 著者照会は `CacheHost` ごとにまとめる。
  both は同一ホストで1回、グループは
  ホストごとに分ける。100人/ステップの分割は
  現行のまま、ホストを跨いでも壊れない形にする。
- ミュートは取得時点でサーバー側適用済みの
  結果が返るのが両 API の通常挙動で、
  fedisum 側のミュート機構は passive 廃止で
  削除済み。グループで「どこかでミュート
  されていたら除外」の和集合をやるには、
  ミュート一覧の取得機構を新しく作る必要がある。
  これは共通部品には入れず、判断点として残す
  （第4節）。当面は取得元サーバーの適用結果を
  そのまま使う。

### C7. 配分（最低保証＋新しい順、会話単位）

両設計で同じ形に決まっている配分を、
純粋関数として切り出す。

```go
// internal/pipeline/allocate.go
type allocInput struct {
    Sources []sourceAlloc // ソースごとの included 会話単位一覧
    TotalCap int          // 合体後の総量上限（会話単位）
    TokenCap int          // トークン見積もり上限（0 = 無効）
}
func allocate(in allocInput) (kept []norm.NormNote, dropped map[string]int)
```

- 数える単位は会話単位（畳み込み後の先頭1件）。
  LTL 設計の決定をグループにも当てる。
- 手順: 各ソースに最低保証 `Guarantee` 件を
  新しい順に確保し、残り枠を全体で新しい順に
  配る。保証に届かないソースの余りは残り枠へ
  回す。重なったノート（帰属が複数）は
  どちらの保証にも数えてよい。
- 総量上限の決め方は第4節で揃える。
  both は `max_notes` の2倍（既定4000）、
  グループは逓減式が候補だったが、
  ここをどう揃えるかが残る判断点。
- トークン上限は件数と併記し、先に当たった方で
  止める（LTL 設計の推奨）。
- 配分で落ちた分は除外理由 `allocated_out`
  （仮）として統計に出す。打ち切り・間引きと
  区別して表示できるようにする。

### C8. 時間バケット間引き

LTL 設計で採用決定済みの間引きを、
配分と同じファイルの純粋関数にする。

- 期間を1時間1バケット（下限6・上限48）に割り、
  バケット上限は `ceil(総量上限 / バケット数)`、
  バケット内は等間隔抽出、余り枠は再配分。
- 割り当て時刻は会話の最新返信時刻
  （畳み込み時に先頭へ持たせる。`ThreadCount` と
  同じ場所に `ThreadLastMs` を足す形）。
- 順序は、最低保証分はソースごとに間引き、
  残り配分は合体後全体で間引く
  （LTL 設計の推奨）。グループでも同じ。
- 溢れていない run には当てない。
  単体 HTL にも当てるかは LTL 設計の判断点の
  まま（推奨は全対象共通）。
- 間引いた件数は統計と注記に出す
  （「期間全体から時間で均して抽出」）。

### C9. quota weight・先行確保・返却・予約

- `run_quota` に `weight` 列を足す（既定1）。
  `counted` の二値は互換のため残し、
  数える行は weight>0 とする。
  集計は `SUM(weight)` に変える。
- 先行確保: run 開始時に weight 分を数える。
  残り枠が weight に足りなければ開始できない。
  現行の「失敗した回は数えない」は、
  失敗確定時の返却（weight を0に戻す）として
  実装する。部分成功は返却しない。
  手動・daily 共通（LTL 設計で決定済み）。
- 予約: daily both の追加1枠は設定時点で確保する
  （決定済み）。予約は run とは別の行として
  `run_quota` に持つか、専用の小さい表にする。
  推奨は `run_quota` に `kind` 列
  （`run` / `reserve`）を足して同じ集計に乗せる形。
  予約は常に1枠分だけ保持し、日替わりで
  持ち直し、モード変更で解放、daily both の
  失敗確定で返却してその日は再予約しない。
  グループ daily の重み増分も、同じ予約の
  仕組みで確保できる（第4節）。
- weight の数値は第4節で揃える。
  both 手動=2、daily both=1（無料分を引いた分）、
  単体手動=1、単体 daily=0 が LTL 側の決定。

### C10. 部分成功と警告表示

- ソース単位の失敗（取得エラー、トークン失効）は
  そのソースを `failed` にして次へ進む。
  全ソース失敗のときだけ run を失敗にする。
- 失敗の記録は `run_sources.error` と
  result_json のソース別統計に入れる。
  エラー文は既存の切り詰め（apierr）を通す。
- 表示はまとめページの対象行の下に注記を出す
  （LTL 設計の文案を一般化する）。

  > ローカルの取得に失敗したため、ホームだけの
  > まとめになっています。
  > @user@host の取得に失敗したため、その
  > アカウント分は含まれていません。

- quota は部分成功では返却しない（C9）。
  通知 DM には部分成功であることを添えるかは
  実装時の判断でよい。

### C11. 対象・帰属の表示と統計

- result_json に `sources` 配列を入れる。
  各要素は source_key、label、kind、account、
  fetched、summarized（会話単位）、truncated、
  feed_short、feed_from_ms、failed、error。
  重複除去で消えた件数は run 全体の統計に持つ。
- まとめページのメタ情報に「対象」行を足す
  （LTL 設計の仕様）。グループでは対象行に
  アカウント一覧を出し、対象別件数を添える。
- 一覧のタグは、ホーム単体以外で出す
  （「ローカル」「ホーム＋ローカル」
  「グループ」等）。API の一覧・本文にも
  `target` と `sources` を足す（互換を壊さない
  追加）。
- 打ち切り・間引き・配分落ちの注記は、
  ソースごとに実効範囲が読める形にする
  （LTL 設計の「正直さ」の仕様を一般化）。

### C12. 設定保存

- both / daily モードは `accounts.settings_json`
  （`daily_target`、`last_target`）。決定済み。
- グループは表が要る（第3節）。
  グループの daily 時刻、雑まとめ設定の
  置き場所は第4節で揃える案を出す。
- 設定の読み書きは web 側に寄せ、pipeline は
  開始時に解決済みの `[]sourceSpec` と
  weight を受け取るだけにする。

## 3. スキーマ版5の共通化案

LTL とグループで版を取り合わず、**版5に
両方の土台をまとめて入れる**ことを推奨する。
理由は、共通部品（C3・C4・C9）が両方に必要で、
分けて入れると同じ表を2回触ることになるため。
グループの表だけ先に入れて使わない期間が
あっても害はない。

版5に入れるもの:

1. `runs.target`（`htl` / `ltl` / `both` /
   `group`、既定 `htl`）
2. `runs.group_id`（NULL 可）
3. `run_sources` 表（C3）
4. `run_notes.source_key` 列＋主キー再構築（C4）
5. `run_quota.weight` 列＋`kind` 列（C9。
   予約行のため。既存行は weight=counted、
   kind=`run` で埋める）
6. `groups` / `group_members` 表

```
groups(
  id VARCHAR(32) PRIMARY KEY,
  owner_account_id VARCHAR(32) NOT NULL, -- 主アカウント
  daily_hour SMALLINT,
  daily_last_ms BIGINT,
  last_until_ms BIGINT,
  settings_json {text} NOT NULL,
  created_ms BIGINT NOT NULL
)
group_members(
  group_id VARCHAR(32) NOT NULL,
  account_id VARCHAR(32) NOT NULL,
  joined_ms BIGINT NOT NULL,
  PRIMARY KEY (group_id, account_id),
  UNIQUE (account_id)  -- 1アカウントは1グループまで
)
```

- `group_members.account_id` の UNIQUE は、
  「グループに含まれるときは daily はグループ側
  だけ発火」の決定を守るため。複数グループ
  所属を許すと daily の発火判定が曖昧になる。
- export は版を上げて上記を全部含める。
  旧 export の import は欠落を既定値で読む。
  API トークンの export 取り込み選択のような
  秘密は含まれないので、選択肢は増やさない。
- PHP ポートと版番号を共有する作法のため、
  版5は PHP 側にも同じ内容で入れる。
  主キー再構築の手順は方言ごとに確認が要る。
- 版5を分ける場合の代替: 版5=共通土台
  （1〜5）、版6=グループ表（6）。
  グループ実装がだいぶ後になる見込みなら
  こちらでもよいが、移行コードは1回で済む
  方が楽なので、まとめる案を推奨する。

## 4. グループ設計の未決を LTL 設計と揃える案

### 揃えられるもの（推奨）

- **最低保証**: LTL の各対象1000件を、
  グループでも各アカウント1000件に揃える。
  ただし総量上限との関係で下記の調整が要る。
- **雑まとめ**: 現行規則のまま出す（LTL 決定）。
  設定の置き場所はグループの `settings_json` に
  持ち、未設定なら主アカウントの設定を使う。
- **メンション**: 別枠表示（LTL 決定）。
  アカウント別に分けて出し、上限は
  グループ設計案の `100 + 50×(N−1)` を採用。
  話題の要約素材には混ぜない。
- **会話単位**: 配分・間引き・統計は会話単位で
  数える（LTL 決定）。取得上限は生件数。
- **時間バケット間引き**: グループにも同じ
  部品を当てる。保証分はアカウントごと、
  残りは全体で間引く。
- **部分成功**: 1アカウント失効は部分成功＋警告、
  全滅だけ失敗（両設計で一致済み）。
  quota は部分成功では返却しない。
- **失敗時の枠返却**: daily・手動とも失敗確定で
  返却（LTL 決定をグループにも当てる）。
- **期間の起点**: グループ専用 `last_until_ms` を
  持ち、個別アカウントの起点は動かさない
  （グループ設計案）。both が HTL の起点を
  進めない決定と同型で、揃っている。

### 揃え方に判断が要るもの

- **総量上限と quota weight の釣り合い。**
  LTL both は総量4000（単体の2倍）で weight=2。
  グループ設計の逓減式は総量
  `1000 + 500×(N−1)`（screening 後、上限2500）で
  weight 1 / 1.5 / 2 だった。単位も
  （取得生件数か screening 後か）揃っていない。
  揃えるなら、総量上限を会話単位で
  `max_notes × weight` とし、weight は
  N=2 で2、N=3 で2（上限）か3か、が論点。
  最低保証1000件×N と総量上限の関係もここで
  決まる（N=3、総量4000なら保証3000＋残り1000）。
  LLM コストは総量に比例するので、
  「枠と総量を比例させる」LTL の原則を
  グループにも当てるのが一貫する、というのが
  推奨。ただし reduce の入力予算は固定で、
  素材を増やしてもまとめは長くならないため、
  N=3 で総量6000・weight=3 が割に合うかは
  実地の品質で判断したい。
- **アカウント数上限**: 既定3案のまま。
  直列取得の時間（N×最大約50秒）と
  総量上限の釣り合いで決める。設定可能にする。
- **ミュート和集合**: 共通部品には入れない（C6）。
  やるならミュート一覧取得の新機構が要り、
  権限スコープの追加（再認可）も絡む。
  当面は取得元サーバーの適用結果のみとし、
  実地で困ったら検討する、を推奨。
- **daily の発火と予約**: グループ daily は
  グループ側だけ発火（決定済み）。
  weight の増分（無料分を超える分）は
  daily both と同じ予約の仕組みで設定時に
  確保する形を推奨する。メンバー個別 daily は
  参加中は無効と画面に明示し、外れたら戻る。

### 残る判断点

- 総量上限と weight の数値（上記）。
- アカウント数上限の既定値。
- ミュート和集合をやるかどうか。
- 再認可なし即切り替えをグループ紐付けと
  セットで入れる時期（おき決定済みの方針で、
  実装はグループ第2段階以降が自然）。
- main へ設計メモ群を合流させるかどうかと時期。

## 5. 実装段階の提案

共通部品から入り、単体 → both → グループの順に
ソース数を増やす。各段階で動くものを出す。

### 段階0: 共通土台（挙動は変えない）

- スキーマ版5（第3節の全部）。
- C1 ソース抽象、C2 状態機械、C3 run_sources を
  N=1 で動かす。現行 HTL 単体がそのまま通ることを
  既存テストで確認する。
- C4 帰属欄、C5 重複除去（単体ではほぼ無効）、
  C9 weight 列と集計の置き換え（weight=1 のまま）。
- 規模: 中。移行と状態機械の書き換えが中心で、
  利用者向けの変化は無い。ここが一番慎重に
  やるべき段階。

### 段階1: LTL 単体（手動）

- Reader の種別引数化と LTL 実装、トップの
  対象選択（ホーム / ローカル）、対象表示、
  about 文言。前提条件は実機確認
  （Cheripia local-timeline の権限、
  kmyblue / Friendica の public?local=true）。
- 規模: 小〜中（LTL 設計の見積もり通り）。

### 段階2: daily 切り替え（htl / ltl）

- `daily_target` と daily 設定 UI。
- 規模: 小。

### 段階3: both 合体

- C7 配分、C8 時間バケット間引き、
  C10 部分成功表示、C9 の weight 運用と予約。
  ここで複数ソースが初めて本番で動く。
- 規模: 中。

### 段階4: グループ第1段階

- アカウント紐付け導線、グループ作成・参加・離脱、
  グループ run（ソース生成が N アカウントに
  なるだけ）、閲覧権をメンバー全員に、
  bot DM は主アカウントへ。
- 規模: 中〜大。取得・配分・quota は済んでいるので、
  新規は紐付け UI と権限まわりが中心。

### 段階5: グループ daily・即切り替え

- グループ daily（予約含む）、個別 daily の
  無効明示、再認可なし即切り替え。
- 規模: 中。

順序の理由: both（同一アカウント2ソース）は
グループ（複数アカウント）より権限・同意の
論点が少なく、複数ソース基盤の実地検証に
向いている。グループは基盤が固まってから
乗せる方が、紐付けと閲覧権に集中できる。

## 6. 未決事項

- 総量上限と quota weight の数値（第4節）。
  特にグループ N=3 の扱い。
- アカウント数上限の既定値（3案）。
- ミュート和集合の要否。
- スキーマ版5をまとめるか分けるか（推奨はまとめる）。
- 時間バケット間引きを単体 HTL にも当てるか
  （LTL 設計の判断点を引き継ぐ）。
- 同一著者の連投を弱い連鎖として畳むか
  （LTL 設計の判断点を引き継ぐ）。
- 設計メモ群（LTL・グループ・本メモ）の
  main 合流の可否と時期。
