# Instagram DM の Slack 通知

公式アカウントの1対1のDMを約2分ごとに確認します。**返信はInstagramで人が行います。** BotはMetaの読み取り用GETだけを使います。SlackからInstagramへの送信や台帳更新は行いません。

## 通知とリマインド

- 相手ごとに最初の対象DMを親投稿にして運営2名をメンションします。以降の受信と公式側の手動返信は同じスレッドに全文を掲載します。添付はInstagramで確認してください。公式側から始めた会話では、送信だけで親投稿を作りません。
- 新着の受信本文と同じ会話の直前最大4発言は、URLを置き換えてOpenAIに渡します。明らかに無関係な営業・雑談等は転送しません。お礼など会話の終了が明確な場合は共有だけにし、迷う場合は要返信と扱います。
- 最後の要返信DMから24時間経過後、返信がなければスレッドに1回だけ通知します。運営2名のどちらかが最新の通知より後に同じスレッドでBotをメンションし、**「リマインド停止」** と単独で投稿すると、その回の催促を止められます。編集済みの投稿は対象外です。停止指示は催促直前に確認し、次の要返信DMで再開します。

## 本番の準備

初期状態は無効です。GitHub Actionsのリポジトリ変数 `INSTAGRAM_DM_ENABLED` を `true` にした本番リリースだけが通知サービスと専用ジョブを追加します。

1. **Meta**　[統合ログインの利用条件](https://developers.facebook.com/documentation/instagram-platform/instagram-api-with-unified-login/get-started/)と管理画面で、本番の対象者に必要なアクセスレベル、審査、公開モードを確認します。テスターでの成功だけでは一般の送信者との疎通を保証できません。対象のプロアカウント1件に限定し、`instagram_basic` と `instagram_manage_messages` を許可します。後者には送信権限も含まれます。発行時の有効期限を控えてください。
2. **Slack**　外部・組織共有のない非公開チャンネルへBotと運営2名を招待します。Botの `groups:read`、`groups:history`、`chat:write` と、対象スレッドの取得可否を確認します。DM本文を読めるメンバーの範囲と、判定時に外部APIへ送る内容を確認してください。
3. **Google Cloud**　Secret ManagerとCloud StorageのAPIを有効にし、専用の非公開バケットと実行アカウント `instagram-dm@<project>.iam.gserviceaccount.com` を用意します。実行アカウントには対象バケットの `storage.objects.get`、`storage.objects.create`、`storage.objects.delete` と対象シークレットの `secretmanager.versions.access`、デプロイ主体にはこのアカウントへの `iam.serviceAccounts.actAs` を付与します。Metaトークンは改行なしでSecret Managerの `instagram-dm-token` に登録します。毎回 `latest` を参照するため、更新時は新しいバージョンを追加します。
4. **GitHub Actions**　既存の `APP_SECRETS_PROD_YAML` の `env_variables` に `SLACK_BOT_USER_OAUTH_TOKEN` と `OPENAI_API_KEY` が必要です。別途、下表の全項目を1つのJSONにしてリポジトリシークレット `INSTAGRAM_DM_CONFIG_JSON` に保存します。実値をコード、PR、ログに記載しないでください。

| キー | 値（配列以外はすべて文字列） |
|---|---|
| `project`、`bucket` | デプロイ先のプロジェクトID、専用バケット名 |
| `instagram_id`、`instagram_username` | 公式アカウントの数字のID、@を除いたユーザー名 |
| `team`、`channel`、`channel_name` | SlackワークスペースID、通知先ID、先頭の # を除いた名前 |
| `bot_user`、`leads` | BotのユーザーID、運営2名の異なるユーザーIDの配列 |
| `mode` | 接続確認用の `check` または運用用の `live` |

## 開始と検証

変数を `true` にして、承認済みのリビジョンで通常の本番リリースを実行します。Hub本体のデプロイとリリース通知を伴います。App Engineの `instagram-dm` サービスに管理者限定のCron `/tasks/instagram-dm/sync` が1件追加されます。

- **認証待ちで先に配備する場合**　初回の `live` で状態ファイルがなく、トークン取得が403または404なら、Slackの宛先を確認して `stage=waiting-credential` で待機します。Instagramへの接続・通知はまだ始まりません。**認証情報の登録と権限付与が揃うと、次の定期実行から自動で開始します。** 登録後も待機が続く場合はSecret Managerの設定を確認します。
- **接続だけを確認する場合**　トークンを用意し、`mode` を `check` にして配備します。`mode=check stage=ok sent=0` でSlackの宛先、公式アカウント、会話一覧、通知状態の読み取りが成功です。本文取得、AI判定、Slack投稿、状態保存は行いません。配信開始には `live` に変更して再リリースします。
- **開始時点**　状態がない `live` の初回成功時に起点を保存し、その実行の開始秒の翌秒以降を対象にします。開始前の本文は会話履歴にも使いません。以後は前回の処理時刻から3分重ねて取得し、転送済みのDMを除外します。許可された架空の新着で親投稿・手動返信・停止指示を確認してください。

## 障害と停止

- ログの `stage`、`sent`、`blocked`、`windows` を確認します。認証・読み取り・判定失敗時は該当箇所を直し、次回の実行を確認します。スレッドを読めない場合、その催促は送りません。
- 1回95秒、会話一覧は25件×10ページ、各会話は直近20件、停止確認は15件×20ページが上限です。`window` は直近20件より古い新着を取りこぼした可能性があるため、受信箱と照合します。AI入力は1発言4,096文字までで、超過時は要返信扱いです。Slack本文は128 KiB、見出し等を含め50ブロックまでです。
- 専用バケットの `state-v1.json`（最大2 MiB）に、識別子のハッシュ、投稿時刻、催促予定などを保存します。本文やユーザー名は保存しません。`unconfirmed` は投稿結果が不明なため、該当会話を自動再送しません。ジョブを停止し、InstagramとSlackを照合して不足分を補い、管理者が世代番号を照合して該当会話の投稿時刻・催促予定・処理済み情報と `Pending` を修復します。状態ファイル全体を消すと開始点とスレッドの対応を失います。
- 緊急時は当該Cronだけを停止し、必要に応じて今回のMeta連携を解除します。以前の版に戻す際はジョブを止めたまま承認済みの版を再配備します。恒久停止は変数を `false` にして通常の本番リリースを再実行します。変数の変更だけでは稼働中のジョブは止まりません。既存の他ジョブを維持するため、素の `cron.yaml` 単体の配布は避けます。復旧時は既存の状態を維持して `check` から確認し、停止中のDMも照合してください。
