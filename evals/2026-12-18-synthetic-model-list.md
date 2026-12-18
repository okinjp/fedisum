# Synthetic モデルリストの変化（2026-12-18、本番 jasmine で確認）

- `/openai/v1/models` の一覧（全14件）から `hf:deepseek-ai/DeepSeek-V4.1-Flash-1017` が消え、後継スナップショット `hf:deepseek-ai/DeepSeek-V4.1-Flash-1214` が載っている。
- ただし旧名 1017 への chat completions は 2026-12-18 時点で 200 で応答する（リスト外でもルーティングは継続）。fedisum 起動時の「model not in the provider's model list」警告はこの差分が原因で、実害はまだ無い。
- `hf:openai/gpt-oss-120b`（syn-oss）はリストに残っている。
- リスク: 旧名のルーティング終了は無告知の可能性がある。1214 は未評価スナップショットなので、切り替えるなら評価してから。現行判断は未決定（おき確認中）。
- ついで: 同日の本番障害は Chutes でも Synthetic でもなく、reduce の出力上限 3000 トークンでの切り捨てだった。本番設定で DeepSeek 組（syn-ds/ng-ds/or-ds）の max_output_tokens を 6000 に引き上げ済み。
