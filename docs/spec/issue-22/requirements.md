# Context

## 入力

- Issue #22「brew: Brewを3フェーズに分割し、Subject内を並列化する」
  <https://github.com/siro33950/knowbrew/issues/22>（本要求の唯一の正本）
- Issueが末尾で参照する検証記録
  `/Users/siro33950/Documents/main/01_Inbox/dev/knowbrew/knowbrew-brew-scale.md`
- 本変更が前提とする既存Spec
  - `docs/spec/issue-15/requirements.md`
  - `docs/spec/issue-15/behavior.md`
  - `docs/spec/issue-15/design.md`
- Issueが行番号付きで引用する現行実装
  - `internal/application/brew/brew.go`
  - `internal/application/brew/organize.go`
  - `internal/domain/knowledge.go`
  - `internal/adapters/query/query.go`
- 調査で確認した関連実装
  - `internal/adapters/llm/runner.go`
  - `internal/adapters/llm/result.go`
  - `internal/adapters/config/config.go`
  - `internal/adapters/query/gateway.go`
- `docs/Architecture.md`（依存方向と層責務。本変更でも従う）

## 現行パイプライン

issue #15 で確定した段構成をそのまま前提とする。

```text
セッションログ ─draw前段─▶ Feedstock ─draw後段─▶ 未整理Knowledge ─brew─▶ 整理済みKnowledge ─承認─▶ distill ─▶ documents
```

Drawは1ターンを単独で読み、既存Knowledgeと照合せずに未整理Knowledgeを書き出す。したがって出力には、同じ主張の繰り返し、以前の決定を覆す決定、言い回しの違う同一主張が混ざる。BrewはSubject単位でその山を「いま有効な主張だけの集合」へ畳む。

headは「いま有効な主張」を指す。Knowledgeは上書きも削除もされず、`supersedes` / `superseded_by` で改訂の連鎖を残す。その連鎖の先端がheadである。

## 確定済みの制約

- BrewはSubject単位で処理し、Subjectを持たないKnowledgeはBrewの処理対象に含まれない（issue #15 R-009 / B-012）。
- Brewはセッションログを読まない。入力は未整理Knowledgeと対象Subjectの整理済みKnowledgeだけである（issue #15 R-012 / B-018）。
- Knowledgeのライフサイクル状態（pending / active / superseded / invalidated）と遷移規則、承認の手段（`approved: true`）、Distillの入力、SessionStartの文書組み立ては変わらない（issue #15 R-021）。
- 相反する主張の新旧は処理順ではなくデータで決まる（`CompareFeedstocks`、`internal/domain/knowledge.go:272`）。
- 同一feedstockに由来する2件は相反する主張として扱えない（`internal/domain/knowledge.go:265`）。
- 検索索引 `documents_fts` は既に `tokenize='trigram'` で作られている（`internal/adapters/query/query.go:300`）。
- 整理済みでないKnowledge（`organized_at` なし）は検索索引に入らない（`internal/adapters/query/query.go:553`）。したがって未整理Knowledgeは、承認にもDistillにも検索にも到達しない。整理を通す件数は削減できない。
- `docs/Architecture.md` の依存方向と層責務に従う。

## 置き換える既存要求

本変更は、issue #15 で確定した次の要求を置き換える。置き換え後に観測結果が変わる点もあわせて記録する。

- issue #15 R-013 / B-020（BrewはSubjectのKnowledge head全体を関係判定の視野とし、検索結果の上位N件に限定しない）をR-009が置き換える。Brewはhead全体を一望しなくなり、候補の上限外にあるheadとの関係は整理結果に反映されない。既存Specに対する非互換な変更である。
- issue #15 R-016 / B-025（Brewは未整理Knowledgeを破棄でき、破棄されたものは承認対象にも検索にも現れない）をR-008が置き換える。破棄と判定された入力はレコードとして残り、`organized_at` を得てinvalidatedになるため、`--include-retired` を指定した検索結果に現れる（`internal/adapters/query/query.go:553`, `:988`）。承認対象にならない点は変わらない。既存Specに対する非互換な変更である。
- issue #15 B-024（同じ入力でのBrew再実行は変更を生まない）は、1 Subjectを1トランザクションで反映する前提の下で成立していた。本変更は整理の反映を入力の集合ごとに分けるため、一部の入力だけ整理が適用されない状態が正常な結果として生じる。再実行に関する要求は、この状態を含む形でR-007が定める。

## 実行規模と実測値

検証記録が報告する2026-08-24時点の実測値は次のとおりである。

| Subject | 未整理Knowledge |
|---|---:|
| releash | 22,394件 |
| （Subjectなし） | 5,594件 |
| no9-monorepo | 4,369件 |
| knowbrew | 3,346件 |
| docs | 371件 |
| user | 357件 |
| no9-revenue-server | 251件 |
| no9-database | 107件 |
| go-epub | 56件 |
| no9-other | 整理済み17件 |

- 未整理Knowledgeは合計37,320件。整理済みは17件のみ。
- Feedstockは20,941件、うち抽出済み20,937件。1 Feedstockあたり平均1.75件。
- ターン流入は定常で150〜200件/日。
- 「Subjectなし」の5,594件はBrewの処理対象外である。
- issue #15 時点の想定規模はKnowledge 479件であり、現在は77倍にあたる。

検証記録が実測した、分割後の構成の性能は次のとおりである。

- 未整理入力50件を1回のLLM呼び出しへ渡して意味集合へ分割した結果は、19集合・最大16件・所要83.5秒であり、同じ集合に属すべき28ペアの取りこぼしは0だった。
- 整理済みKnowledgeの候補生成の再現率は、母集団10,000件に対し、全文検索の上位200件で85.7%、ベクトル検索の上位200件で66.1%、両者の和集合の上位200件ずつで94.6%（候補は平均375件）だった。ベクトル検索単独の上位30件では30.4%にとどまる。
- LLM出力における入力IDの欠落は、試したすべての出力形式で観測された。

# Outcome

## 対象者

- knowbrewを使って自分のセッションログから知識を蓄積し、承認する利用者。
- knowbrewの実行コストと実行時間を管理する運用者。

## 現在の問題

1. **Brewがほぼ全面的に失敗する。** 9 Subjectのうち成功は1件で、未整理37,320件に対し整理済みは17件しかない。Knowledgeが承認にもDistillにも検索にも到達しない。
2. **Subject内に並列の余地が構造的に存在しない。** 1 Subjectを1回のLLM呼び出しで処理し、その1回に未整理入力全件と整理済みhead全件を載せるため、プロンプトを分割できない。
3. **Subject単位の並列が機能しない。** Subjectは9件しかなく、最大のreleash 1件が全体の60%を占めるため、最大のSubjectが単一ワーカーに固定される。
4. **規模と無関係な失敗が残る。** 同一feedstockに由来する2件を相反する主張と判定する誤りと、関係先に自分自身を選ぶ誤りは、プロンプトと出力スキーマがドメイン制約を表現していないことによるもので、並列化しても解消しない。

## 変更後に実現する状態

Brewの処理を、Subject全体を一望する1回の判定から、関係が成立しうる入力ごとの集合を単位とする処理へ分割する。

| | 現在 | 変更後 |
|---|---|---|
| 1回のLLM呼び出しが見る範囲 | 対象Subjectの未整理入力全件 × 整理済みhead全件 | 分割の1バッチ、または1対1のペア |
| 並列単位 | Subject | 関係が成立しうる入力の集合 |
| 関係判定の視野 | 整理済みhead全件 | 検索で引いた候補 |
| 処理済み未整理Knowledgeの扱い | 破棄・統合したものは削除 | 削除せず、head・superseded・invalidatedのいずれかで保持 |

これにより、実時間が入力件数ではなくワーカー数でスケールし、最大のSubjectも単一ワーカーに固定されなくなる。あわせて、規模と無関係なドメイン制約違反と、LLM出力のID欠落による取りこぼしを解消する。

# Current Behavior

## `knowbrew brew` が9 Subject中8 Subjectで失敗する

再現手順と観測結果:

1. 未整理Knowledgeを持つSubjectが9件ある状態（上記の実行規模）で `knowbrew brew` を実行する。
2. Subject選択は9件、成功は1件（no9-other、整理済み17件）、失敗は8件になる。

失敗理由の内訳は次のとおりである。

| 理由 | Subject |
|---|---|
| `argument list too long` | releash / no9-monorepo / knowbrew |
| `LLM backend timed out after 5m0s` | docs / user / no9-revenue-server |
| `conflicting Knowledge shares source feedstock` | go-epub |
| `relation target ... is not an initial head or earlier input` | no9-database |

## 1 Subjectを1回のLLM呼び出しで処理する

`processSubject` は、対象Subjectのスナップショットから1つのプロンプトを組み立て、`Runner.Run` を1回だけ呼ぶ（`internal/application/brew/brew.go:202`, `:208`）。プロンプトのペイロードには、対象Subjectの未整理入力全件（`unorganized_knowledge`）と整理済みhead全件（`organized_heads`）が入る（`internal/application/brew/organize.go:145`）。検索や件数上限による絞り込みは行わない。

releashでは未整理入力22,394件でペイロードが13.1MBになり、`ARG_MAX`（1MB）を超える。

## プロンプトをコマンドライン引数で渡す

`codex-cli` バックエンドはプロンプトを実行引数の末尾に付けて `codex` を起動し（`internal/adapters/llm/runner.go:148`）、`claude-cli` バックエンドは `-p <prompt>` として渡す（`internal/adapters/llm/runner.go:109`）。プロンプトが `ARG_MAX` を超えると `argument list too long` で失敗する。

## LLM呼び出しのtimeoutは既定5分である

`DefaultLLMTimeout = 5 * time.Minute`（`internal/adapters/config/config.go:23`）であり、`[llm] timeout` で設定できる。超過時は `LLM backend timed out after 5m0s` を返す（`internal/adapters/llm/runner.go:175`）。

## 並列単位はSubjectであり、`--max` もSubject数を絞る

`RunWithOptions` は未整理Knowledgeを持つSubject名を集め、`--max N` でその件数を上限N件に切り（`internal/application/brew/brew.go:79`, `:81`）、ワーカープールでSubjectを並行処理する（`internal/application/brew/brew.go:104`）。並列度は `[draw] concurrency` を流用する（`internal/adapters/cli/root.go:330`）。1 Subjectあたりの規模を抑える指定は存在しない。

## プロンプトにheadのfeedstocksとsupersedesを載せる

プロンプトへ渡すKnowledgeは `feedstocks` と `supersedes` を含む（`internal/application/brew/organize.go:53`）。プロンプト本文はこの2項目の使い方を指示しておらず、feedstock根拠の統合とsupersedes連鎖の更新はドメインが機械的に行う。

## プロンプトと出力スキーマがドメイン制約を表現していない

- 相反する主張の判定では、入力と関係先が同じfeedstockを共有していればドメインが拒否する（`internal/domain/knowledge.go:265`）。プロンプト本文には同一feedstock由来同士を関係付けない旨の規則がない（`internal/application/brew/organize.go:152` 以降のプロンプト本文）。go-epubの失敗はこれにあたり、同一ターンから `property` と `decision` が出るのは抽出の構造上ふつうに起きる。
- 関係先の指定は出力スキーマ上では単なる文字列配列であり（`internal/adapters/llm/result.go:103`, `:111`）、入力IDの列挙になっていない。自己参照を出力段階で防げない。no9-databaseの失敗は関係先が自分自身だったことによる。

## 入力IDの過不足はプラン全体としてのみ検証される

`domain.OrganizeKnowledge` は、プランが未知の入力を参照していないこと、同じ入力を繰り返していないこと、いずれの入力も落としていないことを検証する（`internal/domain/knowledge.go:159`〜`:173`）。検証は `ApplyOrganization` のトランザクション内で行われるため、違反があるとそのSubjectの処理が丸ごと失敗し、成立していた処置も反映されない。

## 破棄・統合された未整理Knowledgeは削除される

処置が `discard` または `equivalent` の入力は保持対象にならず（`internal/domain/knowledge.go:296`）、消費済みとして記録され、トランザクションで削除される（`internal/application/brew/organize.go:230`〜`:238`）。`equivalent` では入力のfeedstock根拠だけが関係先へ統合され、入力レコード自体は残らない（`internal/domain/knowledge.go:233`）。

## 全文検索のキーワードを空白で区切りANDで連結する

キーワードは `strings.Fields` で空白区切りに分解され（`internal/adapters/query/query.go:1222`）、各語を引用符で囲んで `" AND "` で連結した式が `documents_fts MATCH` に渡される（`internal/adapters/query/query.go:1239`）。索引は `tokenize='trigram'` である（`internal/adapters/query/query.go:300`）。

このため日本語の自然文はキーワード1語として扱われ、その文字列全体を部分文字列として含むレコードにしか一致しない。この構築処理は `knowbrew knowledge` / `knowbrew feedstock` / `knowbrew document` のキーワード検索とハイブリッド検索が共有する唯一の実装である（`internal/adapters/query/query.go:836`、`internal/adapters/query/gateway.go:187`, `:361`, `:386`, `:434`）。

再現手順と観測結果:

1. 日本語のstatementを持つKnowledgeが索引にある状態で、その一部だけを含まない別の日本語文をキーワードにして `knowbrew knowledge -- <日本語文>` を実行する。
2. キーワード文字列全体を部分文字列として含むレコード以外は返らない。検証記録は、この構築のため既存のベクトル検索評価で全文検索側の指標が全項目0.0000になったと記録している。

# Scope / Non-goals

## 変更するもの

- Brewの処理構造。1 Subjectを1回のLLM呼び出しで判定する形をやめ、関係が成立しうる入力の集合を単位とする処理へ分割する。
- Brewの並列単位。Subject単位から、入力の集合単位へ広げる。
- Brewの関係判定の視野。整理済みhead全件の一望から、検索で引いた候補へ変える。
- 処理済み未整理Knowledgeのレコードの扱い。削除から、head・superseded・invalidatedのいずれかでの保持へ変える。
- LLMへのプロンプトの渡し方。
- LLMへ渡す既存Knowledgeの情報の項目。
- プロンプトと出力検証におけるドメイン制約の表現。
- LLM呼び出しのtimeout。
- LLM出力を適用する前の入力ID照合の位置づけ。
- 全文検索のクエリ構築。Brewの候補生成と、`knowbrew knowledge` / `knowbrew feedstock` / `knowbrew document` のキーワード検索の双方に及ぶ。
- LLMへ渡す入力バッチの件数の設定。

## 変更しないもの

- 検索索引の定義。`documents_fts` の `tokenize='trigram'` を含め、索引側は変更しない。
- ドメインの処置の種類。既存の破棄・new・equivalent・complements・conflictsで表現し、新しい処置を追加しない。
- Knowledgeのライフサイクル状態と遷移規則、承認の手段、Distillの入力、SessionStartで注入される文書の組み立て方。
- Brewがセッションログを読まないこと。
- Subjectを持たないKnowledgeがBrewの処理対象外であること。
- Feedstockのライフサイクル、Drawの段構成、`knowbrew feedstock` と `knowbrew show <feedstock-id>` の挙動。
- `--max N` がSubject数の上限であること。
- 既存データの移行。既存の未整理Knowledgeをそのまま入力にするため、移行処理は作らない。
- `docs/Architecture.md` の依存方向と層責務。

## 対象外（Issue #22 がNon-Goalとしたもの）

- 候補生成で取りこぼした関係の回収。整理済みhead同士を再照合する工程は作らない。
- 「決定」と「その結果として生じた状態」の照合。両者は語彙を共有せず検索で引けない。

# Requirements

- R-001: Brewは、対象Subjectの未整理Knowledgeの件数にかかわらず、LLMへ渡すプロンプトの大きさを理由に失敗しない。
- R-002: Brewの各LLM呼び出しは、正常な入力に対してtimeoutを理由に失敗しない。timeoutの既定値は、分割後の1回あたりの所要時間の実測に合わせる。
- R-003: Brewは、一つのSubjectの未整理Knowledgeを、互いに関係が成立しうる入力ごとの集合に分けて処理する。異なる集合は並行して処理できる。
- R-004: Brewの実時間は、対象Subjectの未整理Knowledgeの件数ではなく、並行して処理できるワーカー数に応じて短縮される。単一のSubjectが単一ワーカーに固定されない。
- R-005: 並行して処理した整理結果は、同じ入力を逐次に処理した整理結果と一致する。
- R-006: Subjectの処理開始順または完了順が異なっても、各Subjectの整理結果は変わらない。
- R-007: 前回のBrewで整理が適用された入力は、再実行の入力にならず、その入力を理由とするKnowledgeの作成、更新、関係変更は再実行で発生しない。再実行の入力になるのは、前回のBrewで整理が適用されなかった未整理Knowledgeと、前回のBrew以降に追加された未整理Knowledgeだけである。
- R-008: Brewが処理した未整理Knowledgeのレコードは削除されない。すべての入力は、head、superseded、invalidatedのいずれかの状態で保持される。supersededになった入力とその後継は `supersedes` / `superseded_by` から相互に辿れ、invalidatedになった入力は `organized_at` と `invalidated_at` から識別できる。
- R-009: Brewは、整理済みKnowledge headのうち検索で引いた候補を関係判定の対象とする。候補件数の上限は、実測した再現率に基づいて定めた値とする。embeddingが無効、利用不能、またはベクトル検索に失敗した場合は、全文検索だけで候補を生成して処理を継続する。
- R-010: 全文検索は、日本語のように空白で語が区切られないキーワードについて、キーワード文字列全体ではなく、その連続する部分文字列の一致で判定する。3文字以上のキーワードは、その3文字の連続部分文字列のいずれかを含むレコードに一致し、キーワード文字列全体を部分文字列として含むことを条件にしない。
- R-011: 複数のキーワードを与えた全文検索は、いずれかのキーワードに一致するレコードを返し、一致の度合いで順位づける。すべてのキーワードを含むことを条件にはしない。これは `knowbrew knowledge` / `knowbrew feedstock` / `knowbrew document` の既存の挙動に対する非互換な変更である。
- R-012: Brewは、同一のfeedstockに由来する未整理Knowledge同士を、相反する主張として扱わない。
- R-013: Brewは、ある未整理Knowledgeの関係先として、その未整理Knowledge自身を選ばない。
- R-014: LLMの出力が対象の入力IDを過不足なく一度ずつ扱っていない場合、その出力に基づく整理は適用されない。対象の未整理Knowledgeは未整理のまま残り、次回の実行で再び入力になる。
- R-015: Brewが関係判定のためにLLMへ渡す既存Knowledgeの情報には、feedstock由来（`feedstocks`）とsupersedes連鎖（`supersedes`）を含めない。
- R-016: 未整理入力をまとめてLLMへ渡す単位の件数は設定できる。既定値は50件とする。
- R-017: 既存の未整理Knowledge（2026-08-24時点で37,320件）は、データ移行を行わずに新しいBrewの入力になる。

# Assumptions / Open Questions

## Assumptions

- A-001: 全文検索のクエリ構築を「文字3-gramへの分解とOR連結」へ変える対象は、Brewの候補生成だけでなくキーワード検索全体である。`knowbrew knowledge` / `knowbrew feedstock` / `knowbrew document` のキーワード検索も同じ構築を用い、複数キーワードのAND条件は無くなる。（Issue #22 は対象範囲を明記していないため、人間の明示的な確認により確定）
- A-002: embeddingが無効、利用不能、またはベクトル検索に失敗した場合、Brewは失敗させず全文検索だけで候補を生成する。（人間の明示的な確認により確定）

## Open Questions

なし。
