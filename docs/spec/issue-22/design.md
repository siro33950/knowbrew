# Design

## The actual design

### Architecture

#### Brewを三つの判定フェーズと意味集合単位の反映として所有する

`internal/application/brew` が、Subject選択を維持したまま、Subjectごとの処理をPhase 1の分割、Phase 2の畳み込み、Phase 3の既存head照合へ分けて所有する。`internal/application/brew/brew.go` はSubject全体を一回のLLMへ渡す現行フローを廃止し、選択済みSubjectのバッチと意味集合を共通ワーカープールへ投入する。`[draw] concurrency` をワーカー上限として引き続き用いるが、ジョブの単位をSubjectではなくPhase 1のバッチまたは意味集合にするため、一つのSubjectも複数ワーカーで処理できる。

Phase 1は `CompareFeedstocks` とKnowledge IDで安定順序にした未整理Knowledgeを設定件数で分け、各バッチを独立したLLM呼び出しへ渡す。出力はバッチ内IDの完全な分割でなければ受理せず、各IDがちょうど一つの意味集合に現れることを、後続フェーズへ渡す前にapplicationで検証する。Phase 1は既存headを読まず、全バッチを並行して完了できる。

Phase 2とPhase 3は一つの意味集合を同じワーカーが最後まで所有する。Phase 2は集合内を `CompareFeedstocks` 順に処理し、保持中の結論を生成順に1件ずつ比較して、最初の `different` 以外の判定で打ち切る。すべて `different` なら入力自身を新しい結論として追加する。Phase 3はPhase 2が残した結論を生成順に処理し、結論ごとに対象Subjectの既存head候補を検索して関係を決める。集合内は逐次、集合間は並行とし、各意味集合には、その集合に属する入力のうち `CompareFeedstocks` とKnowledge IDで先頭になるものを安定キーとして与える。整理結果の反映順をこの安定キー順に固定するため、同じ入力とsnapshotから得る整理結果はワーカーの実行順に依存しない。

プロンプト、構造化出力、plan組み立ては `internal/application/brew/organize.go` と、同packageに新設するPhase別moduleが所有する。LLM taskはPhaseごとに構造化出力schemaを分けるが、すべて既存のBrew model／effort、read-only sandbox、toolなしの境界を共有する。Phase 1はID集合、Phase 2は1対1の判定、Phase 3は結論と候補集合の判定だけを返し、永続化状態を直接操作しない。根拠は、Applicationがユースケース順序を所有し、LLM出力を外部入力としてDomain検証前に保存しない `docs/Architecture.md` の境界規則である。

#### 意味集合を原子性と再試行の単位にする

Subject単位の `Claimer` は維持し、同じSubjectを別プロセスが同時にBrewしないようにする。一方、claim内では複数の意味集合を並行処理し、永続化transactionは意味集合ごとに短く取得する。transactionは、その集合の元入力すべてと、Phase 2／3で更新または新設したKnowledgeを一括反映する。LLM失敗、構造化出力のID過不足、自己参照、共有feedstock同士の `opposed`、snapshot不一致、Domain検証失敗では、その集合の入力を一件も変更しない。

Phase 1から3のLLM呼び出しは集合間で並行に進めるが、永続化は意味集合の安定キーの昇順へ直列化する。ある集合は、自分より小さい安定キーを持つ集合がすべてcommitまたは失敗を確定した後にcommitする。commit直前に `internal/application/brew` が元入力の未整理状態とdigest、および関係先が現行headであることを再読し、先行集合のcommitで関係先が変わっていた場合は、その集合だけを最新headに対してPhase 3から再評価する。再評価するのは常に安定キーが後の集合であり、どちらが再評価側になるかがワーカーの完了順で変わらない。結果として、集合を安定キー順に逐次処理した場合と同じ最終状態になる。元入力の追加後変更または人間による編集は自動的に上書きせず、その集合を失敗として未整理のまま残す。Drawがsnapshot後に追加した未整理Knowledgeは今回のplanへ混ぜず、次回のBrew入力にする。これにより、成功済み集合は再処理せず、競合集合だけを再評価できる。

#### 既存の五つの処置で入力履歴を保持する

`internal/domain/knowledge.go` は処置の種類と既存ライフサイクルを増やさず、Brewによる処置結果の保存方法を、入力レコードを削除しない形へ変える。Phase 2／3の語彙と既存処置の対応、および保存結果は次のとおりとする。

| 判定 | 既存処置 | 保存結果 |
| --- | --- | --- |
| `different` | `new` | 入力自身を整理済みheadにする |
| `same` | `equivalent` | 結論をheadのまま残し、入力をその結論にsupersededされた整理済みKnowledgeとして残す |
| `partial` | `complements` | 新しい統合Knowledgeをheadとして作り、結論と入力をその統合結果のpredecessorとして残す |
| `opposed` | `conflicts` | `CompareFeedstocks` で新しい方をhead、古い方をsupersededとして残す |
| `invalid` | `discard` | 入力へ `organized_at` と `invalidated_at` を設定してinvalidatedとして残す |

`partial` だけが新しい本文を持つKnowledgeを生成する。`same` は結論の本文、`opposed` は新しい側の本文をそのまま使う。supersessionの向き、相反する主張の新旧、同一feedstock由来の相反禁止、cycleおよびcurrent successorの一意性はDomainが引き続き検証する。Applicationはプロンプトでも同一feedstock由来同士に `opposed` を選ばないよう示し、LLM出力後にも同じ制約と自己参照禁止を検証する。

#### 検索候補生成をBrewのconsumer-side portとして分離する

`internal/application/brew/ports.go` に、対象Subject、結論のstatement、branchごとの上限、および照合対象のKnowledge ID集合から候補IDを返す `CandidateFinder` を置く。head判定はDomainの不変条件であるため、applicationがRepositoryのsnapshotへ `domain.KnowledgeHeadsBySubject` を適用して現行head IDを求め、その集合をportへ渡す。portが持つ責務は、渡された集合の内側で全文検索上位200件とベクトル検索上位200件を選び順位を付けて返すことだけであり、公開検索の表示件数上限やRRF結果は用いない。applicationは返されたIDをRepositoryの正本へ解決し、LLMへ渡す候補から `feedstocks` と `supersedes` を除く。

`internal/adapters/query/gateway.go` がこのportを実装する。候補は対象Subjectに一致し、整理済みで、applicationから渡された現行head IDの集合に含まれるものへ限定する。adapterはsuccessor連鎖やindexのstatusからhead性を導出せず、Domain不変条件を再実装しない（`docs/Architecture.md` のBoundary rules）。全文検索branchはBM25順、ベクトルbranchは `EncodeQuery` とcosine距離順でそれぞれ200件を取得する。和集合は、両branchの小さい方の順位、全文検索順位、ベクトル順位、Knowledge IDの順で整列し、片方にない順位は末尾として扱う。embeddingが無効、encoderを開けない、またはベクトル検索に失敗した場合は、全文検索branchだけの順位を返す。Brew開始時に検索indexを同期し、Brew中は同じencoderとindexを再利用し、完了後に成功した変更を既存どおり再同期する。公開検索の `MaximumLimit = 100` は利用者向け契約として維持し、Brew内部の200件上限には適用しない。

#### CLIバックエンドへプロンプトをstdinで渡す

`internal/adapters/llm/runner.go` は、`codex-cli` と `claude-cli` のプロンプトをcommand argumentから外し、生成済みcommandのstdinへ接続する。Codexはprompt引数に `-` を指定し、Claudeはprompt引数を付けないprint modeでstdinを読む。schema、model、effort、sandbox、tool権限、構造化結果の取得方法は変えない。API／Ollama backendはOSのargv上限を使わないため、既存のrequest body経路を維持する。

#### 主な変更対象

- `internal/application/brew/brew.go`、`internal/application/brew/organize.go`、`internal/application/brew/ports.go` と同packageのPhase別module: バッチ化、意味集合ワーカー、Phase 2／3の安定順序、出力完全性検証、集合単位のplanと原子的反映を所有する。
- `internal/domain/knowledge.go`: 既存五処置から、削除を伴わないhead／superseded／invalidatedへの遷移と統合Knowledgeの構築を所有する。
- `internal/application/agent`、`internal/adapters/llm/result.go`: BrewのPhase別taskと構造化出力schemaを所有する。
- `internal/adapters/llm/runner.go`: command backendのstdin入力を所有する。
- `internal/adapters/query/query.go`、`internal/adapters/query/gateway.go`: 公開全文検索の文字3-gram OR式と、Brew専用の全文／ベクトル候補和集合を所有する。
- `internal/adapters/config/config.go`、`internal/adapters/cli/root.go`: Brew batch sizeの設定、CandidateFinderとencoderのlifecycle、既存CLIへのservice wiringを所有する。

### Interface

`knowbrew brew` のcommand名、`--max N` が選択するSubject数、JSON summaryの既存fieldは変更しない。`[draw] concurrency` はBrewでも並列LLMワーカー数として引き続き使う。設定へ `[brew] batch_size` を追加し、未指定時は50、指定時は1以上を要求する。既存設定fileに同sectionがなくても50として読み込めるため、既存データと設定にmigrationを要求しない。

`[llm] timeout` の既定値は5分から3分へ下げる。分割後で最大の入力になるのは既定batch size 50件のPhase 1呼び出しであり、その実測は83.5秒である。3分はこの実測の約2倍にあたり、変動を吸収しつつ現行の5分より早く失敗を返す。Phase 2は1対1、Phase 3は結論1件と候補集合であり、いずれもPhase 1のbatchより入力が小さい。利用者が明示したtimeoutは既存どおり優先する。

`knowbrew knowledge`、`knowbrew feedstock`、`knowbrew document` のkeyword引数とfilterは維持するが、全文検索の複数keywordはAND条件からOR条件へ変わる。いずれかのkeywordの文字3-gramに一致すれば候補となり、BM25の一致度で順位づける。この結果集合の変更はR-011で明示された非互換境界であり、索引形式や各commandの出力schemaは変更しない。

内部境界の `CandidateFinder` は、applicationが与えた現行head IDの集合の中から、Brewが一つの結論と比較する候補を、全文検索とベクトル検索のbranch上限を保ったまま返す責務を持つ。Brewはquery adapterのDB型や公開検索用 `search.Options` に依存しない。

### Data Model

Knowledgeのidentityとfrontmatter fieldは変更しない。処理対象だった未整理Knowledgeは同じKnowledge IDと本文を保持したまま `organized_at` を得て、判定に応じてhead、superseded、invalidatedのいずれかになる。

`partial` の統合結果だけは新しいKnowledge IDを持つrecordとして作る。`internal/application/brew` がDraw後段と同じ `kn-` prefix付きUUID generatorをDomainへ渡す。統合結果は両側のfeedstock根拠を保持し、時系列上で最新の入力が持つestablishing feedstockを新旧比較の基準にする。元の入力IDを統合結果へ流用しないため、両方の元レコードをpredecessorとして辿れる。新しいversion fieldやPhase進捗fieldは追加しない。

Phase 1のbatch、意味集合、Phase 2の結論リスト、候補順位、未反映planはapplication内の一時データであり、永続化しない。再実行の境界は、元Knowledgeに `organized_at` があるかどうかで既存どおり判定する。

### Database

永続的な正本は引き続きmarkdown storeであり、schema version、frontmatter schema、migrationは変更しない。BrewはtransactionのKnowledge削除を使わず、既存ファイルのstageと統合Knowledgeの新設だけを集合単位でcommitする。

SQLite検索indexのtableと `documents_fts` の `tokenize='trigram'` は変更しない。Brew候補取得には、対象Subject、Knowledge種別、およびapplicationから渡された現行head IDの集合をfilterに適用したうえで、FTS5のBM25上位200件とvector tableのcosine上位200件へ到達するaccess pathを追加する。head性はこの渡されたID集合への所属だけで決め、indexの `status` 列やsupersedes連鎖から導出しない。index側の `status` はfrontmatterの保存値の写しであり（`internal/adapters/query/query.go:585`）、Domainが導出する `EffectiveKnowledgeStatus` と一致しない場合があるためである。このaccess pathは、公開検索結果ではなくR-009が求める整理済みheadだけをbranch上限まで取得するために必要である。

### UI/UX

CLIのみが対象であり、新しい画面や対話操作は追加しない。完了summaryの `changed_subjects` は、一つ以上の意味集合がcommitされたSubjectを既存どおり返す。

keyword検索では、複数keywordを指定したときに一部だけへ一致する結果も表示される。filter、件数指定、token budget、JSON出力形式は維持する。

### Algorithm

Phase 1の入力は設定件数を超えない連続batchとし、LLMが返した全groupを集合として検証する。未知ID、重複ID、欠落IDのいずれかがあればbatch全体を不成立とし、そのbatch由来のKnowledgeは未整理のまま残す。groupとmemberの実行順には、元入力の `CompareFeedstocks` 順とKnowledge IDによる安定順序を再適用し、LLMが返した配列順を並行実行結果の決定要因にしない。

Phase 2は、各入力を現在の結論リストの先頭から1対1で比較し、`different` の間だけ次の結論へ進む。最初に得た `same`、`partial`、`opposed`、`invalid` をDomain処置へ写像して比較を終了する。共有feedstockの組について `opposed` が返った場合はplanを不成立とし、別判定へ読み替えない。Phase 2完了時に、元入力ごとにhead、superseded、invalidatedの終端が一つだけあることをapplicationが検証する。

Phase 3は各結論のstatementを全文検索branchとベクトルbranchへ同時に渡す。全文検索は各keywordをUnicode code pointの連続する文字3-gramへ分解し、重複を除いて引用した後にORで連結する。3文字未満のkeywordは3-gramを作れないため既存のescaped LIKE fallbackを使い、FTS式に載せたkeywordとの間はOR条件にする。両branchに一致した結果は一つの順位へ統合する。順位は、FTS式に一致した候補を先、LIKE fallbackだけに一致した候補を後に置き、前者の内部はBM25順、後者の内部は一致したkeyword数の多い順とし、いずれも既存のtimestampとIDを安定tie-breakに使う。BM25はFTS式に載せたkeywordだけを対象とするスコアでありLIKE fallbackの一致度と同一尺度で比較できないため、両branchのスコアを直接混ぜない。ベクトル候補はstatement全体を `EncodeQuery` へ渡す。各branchの上位200件を切った後に和集合を作るため、片方のbranchだけで200件を使い切っても他方の候補を失わない。

Phase 3のLLM出力が参照できる関係先は、渡した候補の現行headだけとする。結論自身、候補外ID、別Subject、同一feedstock由来との `opposed` を拒否する。一つの意味集合に複数結論がある場合は、先の結論による同一候補の更新を集合内working stateへ反映してから次を判定する。集合の全LLM出力をDomain planへ変換した後、元入力IDが過不足なく一度ずつ終端へ到達したことを再確認してからtransactionを開始する。

検証手段が自明でない箇所は、Phase 1の完全分割とPhase 2／3の判定写像をDomain／application unit test、集合間の並行実行と逐次実行の結果一致・競合再評価・集合単位rollbackをapplication test、文字3-gram OR・短いkeyword fallback・各200件の和集合・head限定をquery integration test、CLI backendのargvにpromptが無くstdinから同じ構造化結果を得ることをLLM adapter testで確認する。既存未整理Knowledgeを変更せず読み込み、Brew後に全入力ファイルが残ることはend-to-end testで確認する。

### Infra

外部service、deploy構成、検索index fileの追加はない。既存のSubject keyed lockとmarkdown transaction journalを使い、lockは別プロセスとのSubject ownership、transaction journalは意味集合commitの回復を担う。embedding encoderはBrew実行につき一度だけ開き、候補検索の全workerで共有し、実行終了時にcomposition rootがcloseする。

## Alternatives Considered

- Subject全体を一つのpromptと一つのtransactionへ載せ続ける案は採らない。入力件数に応じてargv／model入力と所要時間が増え、R-001、R-003、R-004を満たせないためである。
- Phase 1をembedding距離だけで分割する案は採らない。検証記録では関係あり／なしのcosine分布が重なり、どの閾値でも意味集合を分離できなかったためである。
- Phase 3をベクトル上位30件だけにする案は採らない。実測再現率が30.4%であり、FTS5とベクトルの各上位200件の和集合94.6%に達しないためである。
- FTS5索引を作り直す案は採らない。既存 `documents_fts` が既にtrigram tokenizerを使っており、必要なのはquery側の文字3-gram化とOR連結だからである。
- `partial` で元入力IDを統合結果へ流用する案は採らない。元入力自身をsuperseded履歴として残せず、R-008とB-008を満たせないためである。

## Cross-cutting concerns

決定性は、入力、結論、候補、Domain適用対象のすべてへデータ由来の安定順序を適用し、意味集合のcommitと競合時の再評価を安定キー順に直列化することで保つ。LLM応答順やgoroutine完了順は結果の決定要因にしない。Subject claimでSubject間の独立性を維持しつつ、意味集合間ではLLM処理を並行化し、永続化時だけ既存の短いglobal store lockを取得する。

外部入力の安全性は、Phaseごとの閉じた構造化schema、ID集合の完全一致、候補membership、自己参照、共有feedstock、Domain graphの順で検証する。どの検証失敗でも対象集合をcommitしないため、未整理Knowledgeが欠落せず次回のBrewで再試行できる。

性能と可観測性は、Phase 1の最大50件、Phase 2の1対1、Phase 3のbranchごとの最大200件で一回のLLM入力を制限し、worker数とPhase別usageを既存summaryへ集約することで扱う。promptのstdin化はOSのargv上限を回避するが、診断出力へprompt本文を複製しない既存方針も維持する。

## Risks

- Phase 1の評価は50件の一標本であり、異なるbatchへ分かれた関連入力を直接同じ意味集合へ入れることはできない。Phase 3で既存headとして再照合できるまでは別集合として進むため、batch境界での関係取りこぼしがB-003または並行／逐次一致を崩す可能性が残る。
- 候補和集合の94.6%という再現率は未整理Knowledge 10,000件を母集団にした測定であり、実際の整理済みhead集合では未測定である。head集合で順位分布が異なる場合、関係先が200件外へ落ちてR-009の根拠が成立しない可能性がある。
- 既定timeoutの根拠はPhase 1の50件実測83.5秒だけであり、Phase 2とPhase 3の1回あたり所要時間は未測定である。両Phaseの実測が3分に近い場合、既定値のままではR-002を満たせない。決定に必要な観測は、既定batch sizeでのPhase 2判定1回とPhase 3判定1回の所要時間である。
- Phase 3の候補生成は全文検索とベクトル検索の和集合を前提としており、R-009の根拠である再現率94.6%はその和集合の実測である。embeddingが無効または利用不能な環境では、処理は継続するが全文検索単独の85.7%まで再現率が落ちる。
- 検証記録のV5（並行結果と逐次結果の一致）とV6（生成planのDomain制約適合）は未実施である。安定順序と集合単位の再評価がB-005を満たさない、またはPhase別schemaと出力検証がR-012〜R-014の違反を除去しきれない可能性が残る。
