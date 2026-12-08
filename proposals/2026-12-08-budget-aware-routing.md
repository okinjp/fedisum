# 提案: 残量に応じてプロバイダを切り替える(2026-12-08)

状態: **提案**(下の「決定」以外は未決)。おきの「残予算によって戦略を変える」案を、検証結果をもとに整理したもの。fedisum 本体の改修は fedisum 側で判断する。

## 決定(2026-12-08、おき)
- 基本は **DeepSeek V4.1 Flash** を使う。Synthetic Go を目一杯使い、足りない分は **NanoGPT 従量の同じ DeepSeek Flash**(ZDR 固定)に回す。同じモデルなので切り替えても要約の粒度・文体が変わらない。
- **gpt-oss-120b(Synthetic、reasoning low)はユーザーが急増したときのピンチヒッター**。枠の消費は DeepSeek の約 1/5(単発観測)だが、話題が粗くなる(A で 40 → 9)。
- **決定(2026-12-08 11:48、おき)**: あふれた分の受け皿を **NanoGPT 従量から OpenRouter 従量の DeepSeek V4.1 Flash(Sail Research、ZDR 固定)に変更**する。根拠は [evals/2026-12-08-openrouter-deepseek.md](evals/2026-12-08-openrouter-deepseek.md)(同等の品質で約 3 分の 1 の費用、推定)。03:14 の決定のうち、受け皿の部分だけを置き換える。

## 前提(2026-12-08 時点の検証より)
- 主の候補: Synthetic Go($9/月)の DeepSeek V4.1 Flash(reasoning none)。[evals/2026-12-08-synthetic.md](../evals/2026-12-08-synthetic.md)
- 控えの候補: NanoGPT 従量の DeepSeek V4.1 Flash@cloudflare または qwen3.8-27b@tokenwatt(どちらも ZDR に固定)。[evals/2026-12-08-nanogpt-payg.md](../evals/2026-12-08-nanogpt-payg.md)
- 無料の控え: Workers AI の gemma-4-26b、または Groq 無料枠の qwen3.8-27b。

## 残量を取る API(どちらも枠を消費しない。観測)
| プロバイダ | 呼び出し | 返る値 |
|---|---|---|
| Synthetic | `GET https://api.synthetic.new/v2/quotas` | `planWeeklyLimit.percentRemaining`(週の枠の残り %。額は出ない。2% ずつ回復)、`subscription`(5 時間ごとに 500 リクエスト) |
| NanoGPT | `POST https://nano-gpt.com/api/check-balance` | `usd_spendable_balance`(使える残高、USD) |

## 方式(案)
要約 1 回ごとに、始める前に残量を読んで、使うプロバイダを決める。

1. Synthetic の残りが閾値(例: 20%)以上 → Synthetic(DeepSeek Flash)。
2. 足りない → NanoGPT 従量(DeepSeek Flash@cloudflare、ZDR 固定)。
3. ユーザー急増などで NanoGPT の支出が想定を超えそう、または残高が閾値(例: $1)を切った → Synthetic の gpt-oss-120b(reasoning low)に落とす(ピンチヒッター)。
4. それも尽きた → 無料枠(Workers AI gemma / Groq qwen)に回すか、対象ノート数を減らす。
5. どの段でも 402・429 が返ったら次の段へ回す。閾値の予測が外れても止まらない。402 は長期停止として扱う(既存の改修案)。

- 閾値は設定で変えられるようにする。
- 残量 API が失敗したら、前回の値を使うか、主のまま進めて 402・429 で回す。
- 残量の読み取りは 1 回の要約につき 1〜2 リクエスト程度。

## 難しさ・注意
- 実装は小さい(残量の読み取り 2 つと、閾値による分岐、既存のフォールバック)と見込む(推定)。
- Synthetic は % しか返さないので、「あと何回回せるか」の予測は粗い。1 回あたりの消費 % は 12/8 の単発観測しかない(DeepSeek 0.009%、36 ノートの 1 チャンク)。
- 切り替えると要約の文体が変わる。DeepSeek Flash 同士なら差は小さい見込み(推定)。
- 複数ユーザー分を同時に回す場合、残量の読み取りと消費が競合する。閾値に余裕を持たせて吸収する。

## 置かれた問い
- 閾値(20%、$1)と「急増」の判定基準は仮・未定。実運用の消費ペースを見て決める。
- 無料の控えを Workers AI gemma と Groq qwen のどちらにするか。
