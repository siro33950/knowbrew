## B-001: 入力件数によってプロンプトサイズ超過にならない

GIVEN 対象Subjectに未整理Knowledgeが存在する
WHEN BrewがそのSubjectを処理する
THEN 未整理Knowledgeの件数を理由とするLLMプロンプトのサイズ超過で失敗しない

## B-002: 分割後のLLM呼び出しが既定timeout内に完了する

GIVEN 分割後の1回あたりの所要時間を実測した正常な入力がある
WHEN timeoutを指定せずにBrewを実行する
THEN 各LLM呼び出しはtimeoutを理由に失敗しない

## B-003: 関係が成立しうる入力だけを同じ集合として扱う

GIVEN 一つのSubjectに、互いに関係が成立しうる未整理Knowledgeと独立した未整理Knowledgeが存在する
WHEN BrewがそのSubjectを処理する
THEN 互いに関係が成立しうる入力は同じ集合として関係を判定される
AND 独立した入力の集合は互いに並行して処理できる

## B-004: 単一Subject内の処理がワーカー数に応じて短縮される

GIVEN 一つのSubjectに並行して処理できる複数の入力集合が存在する
WHEN 利用可能なワーカー数を増やして同じ入力をBrewで処理する
THEN 単一のSubjectが単一ワーカーに固定されず、実時間が短縮される

## B-005: 並行処理と逐次処理の整理結果が一致する

GIVEN 同じ未整理Knowledgeと既存Knowledge headの集合が保存されている
WHEN 一方を並行して処理し、他方を逐次に処理する
THEN 作成、更新、状態および関係を含む整理結果が一致する

## B-006: Subjectの処理順で整理結果が変わらない

GIVEN 同じ未整理Knowledgeと既存Knowledge headの集合がSubjectごとに保存されている
WHEN Subjectの処理開始順または完了順が異なるBrew実行が行われる
THEN 各Subjectについて同じ整理結果が得られる

## B-007: 整理が適用された入力はBrew再実行で変更を生まない

GIVEN 対象Subjectの前回のBrewですべての入力に整理が適用されている
AND 前回のBrew以降に未整理Knowledgeが追加されていない
WHEN BrewがそのSubjectを再度処理する
THEN 新たなKnowledgeの作成、更新、関係変更は発生しない

## B-008: 処理した未整理Knowledgeを履歴として保持する

GIVEN 対象Subjectに未整理Knowledgeが存在する
WHEN BrewがそのSubjectの整理を完了する
THEN すべての入力レコードは削除されず、head、superseded、invalidatedのいずれかとして保持される
AND supersededになったKnowledgeとその後継は`supersedes`および`superseded_by`から相互に辿れる

## B-009: 検索候補だけを既存headとの関係判定対象にする

GIVEN 対象Subjectに整理済みKnowledge headが存在する
AND 実測した再現率に基づく上限で検索候補が選ばれている
WHEN Brewが結論と既存headの関係を判定する
THEN 検索で選ばれたheadだけが関係判定の対象になる
AND embeddingが無効、利用不能、またはベクトル検索に失敗した場合は、全文検索だけで選ばれたheadが関係判定の対象になる

## B-010: 空白で区切られないキーワードの一部に一致する

GIVEN 検索対象のレコードが、空白で区切られない3文字以上のキーワードの3文字の連続部分文字列を含むが、キーワード文字列全体は含まない
WHEN 利用者がそのキーワードで全文検索する
THEN そのレコードが検索結果に含まれる

## B-011: 複数キーワードのいずれかに一致する結果を順位づける

GIVEN `knowbrew knowledge`、`knowbrew feedstock`または`knowbrew document`の検索対象に、複数キーワードの一部だけに一致するレコードが存在する
WHEN 利用者がその複数キーワードで全文検索する
THEN すべてのキーワードを含まないレコードも検索結果に含まれる
AND 検索結果はキーワードとの一致の度合いで順位づけられる

## B-012: 同一feedstock由来のKnowledgeを相反扱いしない

GIVEN 同一のfeedstockに由来する複数の未整理Knowledgeが同じSubjectに存在する
WHEN Brewがそれらの関係を判定する
THEN それらは互いに相反する主張として扱われない

## B-013: 未整理Knowledgeは自分自身を関係先にしない

GIVEN 対象Subjectに未整理Knowledgeが存在する
WHEN BrewがそのKnowledgeの関係先を決定する
THEN そのKnowledge自身は関係先に選ばれない

## B-014: 入力IDが不正なLLM出力を適用しない

GIVEN LLMの出力が対象の入力IDを欠落、重複、または余分に含んでいる
WHEN Brewがその出力を受け取る
THEN その出力に基づく整理は適用されない
AND 対象の未整理Knowledgeは未整理のまま保持され、次回のBrewでも入力になる

## B-015: 関係判定へ不要な既存Knowledge情報を渡さない

GIVEN Brewが未整理Knowledgeと既存Knowledgeの関係をLLMに判定させる
WHEN LLMへ既存Knowledgeの情報を渡す
THEN その情報に`feedstocks`と`supersedes`は含まれない

## B-016: 未指定時は50件単位で入力を渡す

GIVEN 未整理入力をまとめる件数が設定されていない
WHEN Brewが未整理KnowledgeをLLMへ渡す
THEN 一つの入力単位に含まれる未整理Knowledgeは最大50件になる

## B-017: 設定した件数単位で入力を渡す

GIVEN 未整理入力をまとめる件数が設定されている
WHEN Brewが未整理KnowledgeをLLMへ渡す
THEN 一つの入力単位に含まれる未整理Knowledgeは設定した件数以下になる

## B-018: 既存の未整理Knowledgeを移行なしで処理できる

GIVEN 新しいBrewの導入前から保存されている未整理Knowledgeが存在する
WHEN データ移行を行わずに新しいBrewを実行する
THEN その未整理KnowledgeがBrewの入力として処理される

## 要件IDとBehavior IDの対応表

| Requirement ID | Behavior ID |
| --- | --- |
| R-001 | B-001 |
| R-002 | B-002 |
| R-003 | B-003 |
| R-004 | B-004 |
| R-005 | B-005 |
| R-006 | B-006 |
| R-007 | B-007 |
| R-008 | B-008 |
| R-009 | B-009 |
| R-010 | B-010 |
| R-011 | B-011 |
| R-012 | B-012 |
| R-013 | B-013 |
| R-014 | B-014 |
| R-015 | B-015 |
| R-016 | B-016, B-017 |
| R-017 | B-018 |
