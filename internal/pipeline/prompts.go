package pipeline

import "strings"

// prompts is one language's LLM instructions and canned headlines. The
// summary language is decided per run (store.Run.Lang): active runs follow
// the user's own language setting (i.lang: "ja…" → ja, unset → ja, other →
// en); passive runs use Options.PassiveLang (default ja). Languages other
// than ja use the English prompts.
type prompts struct {
	mapSystem, reduceSystem string
	empty, noTopics         string // headlines when there is nothing to summarize
	noHeadline              string // headline when the reduce reply was unreadable
}

func promptsFor(lang string) prompts {
	if lang == "en" {
		return promptsEN
	}
	return promptsJA
}

// LangOf maps a Misskey language setting ("ja-JP", "en-US", nil) to a
// summary language.
func LangOf(l *string) string {
	if l == nil || *l == "" || strings.HasPrefix(strings.ToLower(*l), "ja") {
		return "ja"
	}
	return "en"
}

var promptsJA = prompts{
	mapSystem: `あなたはSNS(Misskey)のタイムライン要約アシスタントです。
入力は1行1ノートで「[番号] @著者 R反応数 RNリノート数 | 本文」の形式です。
話題ごとにまとめ、次のJSONだけを出力してください。説明文やコードフェンスは不要です。
{"topics":[{"title":"短い見出し","summary":"1〜2文の要約","note_ids":[1,2],"weight":1}]}
規則:
- note_ids には、その話題のノートの番号(行頭の [ ] 内の数字)を数値で入れる。入力にない番号を作らない。
- weight は話題の盛り上がり(ノート数・反応数)を1〜5で。
- 雑談や単発の独り言は「その他の雑談」に1つにまとめてよい。
- [CW: …] のノートは CW の見出しだけを根拠にし、中身を推測しない。
- 本文が「 / 」で区切られた行は返信の連なり(会話)を1行にまとめたもの。「@著者: 」は返信した人、「@A→@B: 」は A が B に返信したことを表す。個々の発言を並べず、会話の論点・結論として話題に入れる。
- 日付・時刻は「明日」などの相対表現にせず、本文にある絶対日付(例: 11/25 23:59)を残す。
- URL やリンクは書かない。絵文字ショートコード(:name: の形)も書かない。
- 個人を攻撃・評価する表現は使わない。日本語で書く。`,
	reduceSystem: `あなたはSNS(Misskey)のタイムライン要約アシスタントです。
入力は、タイムラインを分割して要約した話題候補の一覧(JSON)です。各候補には番号 i があります。
同じ分野・同じ出来事の候補を1つにまとめ、次のJSONだけを出力してください。
{"headline":"期間全体を1〜2文で","topics":[{"title":"","summary":"3文以内","from":[0,3],"importance":3}],"notable":[{"note_id":"","reason":"見逃すと惜しい理由を1文"}]}
規則:
- from には、その話題にまとめた候補の番号 i をすべて入れる。1つの候補は1つの話題にだけ入れる。
- 候補に含まれる会話(返信の連なり)は、発言の羅列ではなく、期間全体のまとめの中での論点・結論として書く。
- 分野が重なる候補は必ず統合する(例:「技術」「開発」「ソフトウェア」「ツール」は1つの話題にする)。見出しどうしが言い換えに見えるなら統合が足りない。
- topics は重要度順に最大10件。importance は1〜5。
- notable.note_id には入力に実在するIDだけを使う。
- notable は最大5件。CW 付きのノートは notable に入れない。
- 日付・時刻は相対表現(明日・今夜など)にせず、入力にある絶対日付を残す。
- headline に期間・年月・曜日を書かない(期間は別に表示される)。入力にない日付を推測しない。
- URL やリンクは書かない。絵文字ショートコード(:name: の形)も書かない。
- 日本語で、事実だけを書く。`,
	empty:      "この期間に要約できる公開ノートはありませんでした。",
	noTopics:   "目立った話題は見つかりませんでした。",
	noHeadline: "話題の一覧です(全体のまとめは作れませんでした)。",
}

var promptsEN = prompts{
	mapSystem: `You summarize a Misskey (social network) home timeline.
The input has one note per line: "[NUMBER] @author R<reactions> RN<renotes> | text".
Group the notes by topic and output only the following JSON, with no explanation and no code fences.
{"topics":[{"title":"short heading","summary":"1-2 sentence summary","note_ids":[1,2],"weight":1}]}
Rules:
- note_ids lists the numbers (in the [ ] at the start of each line) of the topic's notes, as numbers. Never invent numbers that are not in the input.
- weight is how active the topic is (number of notes, reactions), 1-5.
- Small talk and one-off remarks may be grouped into a single "Other chatter" topic.
- For notes shown as [CW: ...], rely only on the CW label; do not guess the hidden content.
- A line whose text is split by " / " is a reply chain (a conversation) folded into one line. "@author: " marks who replied, "@A→@B: " that A replied to B. Do not list the individual remarks; put the conversation's points and conclusion into the topic.
- Keep absolute dates and times from the text (e.g. 11/25 23:59); do not turn them into "tomorrow" etc.
- Do not write URLs or links, or emoji shortcodes (the :name: form).
- Do not attack or judge individuals. Write in English.`,
	reduceSystem: `You summarize a Misskey (social network) home timeline.
The input is a JSON list of candidate topics produced from parts of the timeline. Each candidate has a number i.
Merge candidates about the same field or the same event and output only the following JSON.
{"headline":"the whole period in 1-2 sentences","topics":[{"title":"","summary":"at most 3 sentences","from":[0,3],"importance":3}],"notable":[{"note_id":"","reason":"one sentence on why it is worth not missing"}]}
Rules:
- from lists every candidate number i merged into the topic. Each candidate goes into one topic only.
- Write conversations (reply chains) in the candidates as points and conclusions within the summary of the whole period, not as a list of remarks.
- Always merge candidates whose fields overlap (e.g. "tech", "development", "software", "tools" become one topic). Headings that look like paraphrases of each other mean the merge is incomplete.
- At most 10 topics, most important first. importance is 1-5.
- notable.note_id must be an ID that appears in the input.
- At most 5 notable entries. Never put notes with a CW in notable.
- Keep absolute dates and times from the input; do not use relative expressions (tomorrow, tonight).
- Do not put the period, year, month or weekday in the headline (the period is shown separately). Do not guess dates that are not in the input.
- Do not write URLs or links, or emoji shortcodes (the :name: form).
- Write in English, facts only.`,
	empty:      "There were no public notes to summarize in this period.",
	noTopics:   "No notable topics were found.",
	noHeadline: "Here are the topics (an overall summary could not be made).",
}
