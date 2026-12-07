# 本番ログからの所見と実装側の状態(2026-12-07、てんぷろん)

モデル検証チャット側の共有メモ。素材のノート本文は含まない。時刻は JST。

## gpt-oss は reasoning_effort low で本番では動いている

12/6 評価の結論は「gpt-oss(120b / 20b)は fedisum の送り方では実質動かない
(推論で max_tokens を使い切り Groq が 400 `json_validate_failed`)」で、
reasoning_effort low の比較は未取得だった。本番はその後、Groq の gpt-oss に
`reasoning_effort: low` を自動送信するようになっている
(`daafff42`、設定 `reasoning_effort` で上書き・無効化可。groq-120b の
max_output_tokens は 2500)。本番ログの実績:

- 17:02 の run: groq-120b が reduce 成功(入力 3147 / 出力 1234 トークン、3.2 秒)。
  同 run は mistral-14b・8b の map も全成功。
- 17:35 完了の大きい run(15 リクエスト全成功): groq-20b が map 3 件成功
  (入力 8239 / 出力 863)、groq-qwen 3 件、mistral-14b 4 件、mistral-8b 5 件。
- 17:39 の run: groq-120b 1 件成功(1171 + 577、1.8 秒)、mistral-14b 1 件。

つまり「推論オフ相当の送り方では使えないが、low なら本番の map / reduce で
通る」。品質(網羅率・話題の粒度)が qwen / ministral と比べてどうかは
評価条件での再測が要る。少なくとも構成から外す根拠は今のところ無い。

## reduce 入力の見積もり超過で全プロバイダ適格外になるバグ(修正済み)

17:29〜17:38、大きい run 2 件が reducing で
`llm: no provider can serve this request` を 5 回再試行して最終失敗した。
レート制限ではなく送信前の適格判定で全滅していた。

原因: reduce の話題を予算(先頭 mistral-14b の入力枠 12000 − overhead 900)
に詰めるとき、裸の話題 JSON の推定トークンで数えていて、話題ごとの
`{"i":N, ...}` の包み分を数えていなかった。話題の多い run では最終推定が
12000 を数十トークン超え、mistral 2 つ(12000)も Groq 勢(5500)も
適格外になる。再現: 約 100 トークンの話題 113 件で合計 11064(予算内)
なのに包み込み推定 12092。

修正は main 合流済み(`4173eec`、merge `4b8b4c9`。配備は未確認):

- 話題を包み込みで数え、組んだ入力全体の推定でも検証して末尾から落とす。
- 受けられるプロバイダが無い reduce は、再試行で死ぬ代わりに map 話題
  そのままの fallback で届ける(local が無い構成でフォロワー限定を含む
  run 等も同じ経路)。
- `ErrNoProvider` に stage・推定入力・各プロバイダの拒否理由を付与。
  ログ 1 行で切り分けできる。

関連して、reduce 応答が全プロバイダで max_tokens 切断された場合も同じ
fallback で届ける修正を `tenpu/reduce-truncation-fallback`(`2e66db4`)に
用意済み。合流は上記修正の配備後の様子を見てから、がおきの判断。

## 現在の本番構成と既知の弱点(モデルまわり)

- 構成案 C(混合・全参加): map は ministral-14b → 8b → groq qwen3.8-27b →
  gpt-oss-20b、reduce は 14b → gpt-oss-120b → 8b → qwen。
  open-mistral-nemo は ministral-8b への転送・枠共有を実測して除外済み。
  ministral-3b は不参加(12/6 評価の「reduce に使えない」と一致)。
- 無料枠前提: Mistral 各 2 RPM、Groq 各モデル 30 RPM / 1000 RPD /
  8000 TPM / 200000 TPD。fedisum 専用に全枠を使ってよい(おき決定)。
- ペーシングは間隔 ×1.1 の余裕入り(`73e7280`)。回復した失敗・延期・
  run ごとの llm usage がログに出る。
- 未実装・未確認:
  - 日次予算追跡(429 の解釈のみ。Groq TPD 200K は数えていない)。
    主を Groq qwen に寄せるならここが効いてくる。
  - Mistral 月次枠の Admin panel 確認(おきしか見られず未確認)。
    2027-01-01 の無料終了(402 / code 2314)で前提自体が変わる。
  - 推定トークンと実測のずれの補正。
  - ペーシングと応答時間 EMA はプロセス内メモリのみ(serve + cron work の
    2 プロセスや再起動直後は間隔が二重 / リセット)。
  - 402(残高・枠切れ)を長期停止として扱う改修は提案段階。

## 評価側への問い

- gpt-oss の reasoning_effort low を 12/6 と同じ条件で測ると、網羅率と
  話題の粒度は qwen / ministral 8b に対してどのあたりか。
  → 2026-12-08、Synthetic 上で測定([2026-12-08-synthetic.md](2026-12-08-synthetic.md))。網羅 96%/93% で 8b・qwen より少し低く、A の話題は粗い。Groq 上の low は未測定。
- 主を Groq qwen に移す場合、先頭の入力枠が 12000 → 5500 になり
  チャンクが 168 → 75 ノートに細かくなる。12/6 評価で「168 ノートは
  話題が粗い」だったので品質にはプラス方向のはずだが、リクエスト数と
  TPM / TPD の消費は増える。日次予算追跡なしで回せる範囲はどこまでか。
