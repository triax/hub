# Hubの通知ジョブの配備と移行

[DM通知](instagram-dm.md)と[台帳リマインド](recruit-reminders.md)は
Hubの管理者限定Cronから実行する。以下の実環境操作は運用担当者の承認後に行う。
この変更をマージするとDEVの配備が走るため、**マージ前にDEV用SAを準備する**。

## 実行権限

| 用途 | 本番 | DEV |
| --- | --- | --- |
| サービス | default | dev |
| 実行用SA | `<project>@appspot.gserviceaccount.com` | `hub-dev@<project>.iam.gserviceaccount.com` |
| Secret Manager | instagram-dm-token | instagram-dm-token-dev |
| GCS | 既存のDM状態バケット | テスト専用の別バケット |
| Google Sheets | 既存台帳 | 架空の選手のみの別ファイル |
| Slack・Meta・OpenAI | 本番Bot・公式アカウント・本番キー | テスト専用Bot・アカウント・キー |

Hubの実行用SAはこの2つに限定する。デプロイ用SAとGoogle管理のサービスエージェントは対象外。
機能ごとのIAM分離は失われる。同じ環境の別のHub処理もDMの認証情報と台帳にアクセスできる。
アプリ内の宛先検証やGET制限は、実行用SA自体の権限を制限しない。

- 既存のDatastore・Cloud Tasks等の利用を環境ごとに点検する。DEVに本番用の
  シークレット、バケット、台帳を含む広い権限を付けない。グループ経由の共有も確認する。
- 各SAには対象シークレットの `secretmanager.versions.access`、
  対象バケットの `storage.objects.get/create/delete` を付与する。
  台帳は対象ファイルだけ編集者にし、配信予約の開発者メタデータのみを変更する。
- デプロイ主体に対象SAの `iam.serviceAccounts.actAs` が必要。
  DMの配信版では配備時に対象シークレットの `secretmanager.versions.get` で
  最新版が有効か確認する。値は取得しない。この確認だけでは実行SAの読み取り権限は分からない。

## GitHub Actionsの設定

| 設定 | 本番 | DEV |
| --- | --- | --- |
| Hub認証情報 | APP_SECRETS_PROD_YAML | APP_SECRETS_DEV_YAML |
| DM設定 | INSTAGRAM_DM_CONFIG_JSON | INSTAGRAM_DM_CONFIG_JSON_DEV |
| 台帳設定 | RECRUIT_REMINDER_CONFIG_JSON | RECRUIT_REMINDER_CONFIG_JSON_DEV |
| DMモード | HUB_DM_MODE | HUB_DEV_DM_MODE |
| 台帳モード | HUB_RECRUIT_MODE | HUB_DEV_RECRUIT_MODE |

上3行はシークレット、モードはリポジトリ変数。各機能の設定形式は冒頭のリンクを参照。
モードは `off`（ルート無効）、`check`（読み取りのみ）、`live`（配信）から選ぶ。
本番は両方とも明示する。未設定では配備を中断し、旧フラグの値は引き継がない。
DEVの未設定は無効。DMのJSONの `mode` は有効時に配備モードと一致させる。

DEVでは別途レビューしたテスト設定JSONのバイト列のSHA-256を
`HUB_DEV_DM_SHA256` と `HUB_DEV_RECRUIT_SHA256` に小文字の16進数で登録する。
改行も含め一致が必要。配備に使う値から自動生成せず、各IDと権限を独立に確認する。
設定の照合だけでは環境隔離を保証できない。テストBotは本番チャンネルに招待しない。

Cron一覧はアプリ全体で共有する。**本番ワークフローのみ**が既存定義と両環境の有効な
ジョブをまとめて配備する。DEVの配備はCronを変更しない。
配備するモードごとに、登録する経路を一方に限定する。

| モード | 本番 | DEV |
| --- | --- | --- |
| 読み取り確認 | `/tasks/check/` | `/tasks/dev/check/` |
| 配信 | `/tasks/` | `/tasks/dev/` |

対象はDMの
`recruit/instagram-dm/sync` と台帳の `recruit/remind/{week,meal,eve,follow}`、
定例前サマリーの `recruit/summary`。配信予約の識別子は変更しない。
確認用Cronは説明に「接続確認」が付く。アプリとCronでモードが異なると新経路は404になる。
この場合、配信用URLで再試行せず、両方の配備状況を照合する。
旧Cronと旧アプリがともに配信版の間は配信が続く。切替前に旧ジョブを停止する。
DEVでの初回疎通には、承認済みのCron配備でDEV宛ての定義を先に用意する必要がある。
既存の本番ジョブを維持できるリリース枠を使う。素のcron.yaml単独で配備しない。
本番ワークフローはHub配備とSlackへのリリース告知も伴う。

## 切替と復旧

1. DEV専用SAでDEVを配備し、旧SAの旧DEV版をすべて停止・整理する。
   トラフィック比率が0の版も確認する。DEVから本番リソースへアクセスできないことを
   IAM・共有設定で確認するまで本番SAの権限を広げない。
2. 認証待ちの旧DMジョブをトークン登録・権限変更の前に停止する。
   旧台帳ジョブも切替前に停止する。実行中の処理がないことをログで確認し、
   旧版と新しい経路を同時に動かさない。旧版の識別子、既存Cron一覧、最終配信時刻を控える。
3. 既存のDM状態 `state-v1.json` を同じバケット、アカウント、Bot、宛先で使う。
   世代番号と未確定投稿を確認し、初期化やコピーで上書きしない。台帳も同じファイルと
   日付・種類別の予約を保持する。停止中の欠送候補はSlackと照合する。
4. 必要な権限を付与し、両機能を `check` で配備。対象サービスとSAを確認してから
   「接続確認」のDMと週次ジョブを手動実行する。週次は月曜9時台を避ける。
   DMは `stage=ok`、台帳は `stage=check-ok` で双方 `sent=0` を確認する。
   本文取得、AI利用、投稿、状態書き込み、予約がないことを確認する。
5. 機能単位で配信承認を得て `live` に変更し再配備する。認証情報を登録するだけでは
   `check` から切り替わらない。配信版での一時的な認証障害は権限復旧後に再開し得るため、
   必ず先に対象ジョブを止める。DEVでの実投稿や予約も個別承認後に限る。
6. 緊急時は対象環境のDM1件または台帳5件だけを停止する。恒久停止は対象モードを
   `off` にして該当サービスを再配備し、次のCron配備でも除外を確認する。
   変数変更だけでは停止しない。復旧時は新ジョブ停止後に状態・予約と配信履歴を照合し、
   承認済み旧版と対応するCronを復元する。旧DMの認証待ちによる自動開始に注意し、
   旧台帳の週次確認は時間外に限る。未確定分は自動再送しない。
7. 新経路の安定稼働と復旧手順を確認し、旧版への切戻し期間が終わったら
   旧サービス `instagram-dm` と `recruit-reminder` を廃止する。
   他用途の依存がないことを確認し、旧SA `instagram-dm` と `recruit-writer` の
   IAM、台帳共有、代理実行権限を解除して廃止する。状態バケットと台帳は保持する。
