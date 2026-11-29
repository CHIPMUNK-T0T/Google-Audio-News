# セットアップ手順

GCP へのデプロイは、Windows の PowerShell と gcloud CLI で行う。コマンドはすべて一度だけ実行すればよい。

PowerShell で書くときの注意:

- `$変数` やカンマを含む引数は、全体を `"..."` で囲む。囲まないと、カンマを含む引数の中では変数が展開されない。
- 秘密の値を `|` でパイプして渡さない。PowerShell は末尾に改行を足すので、値に改行が付いたまま登録される。改行なしのファイルに書いてから `--data-file` で渡す。

## 0. 準備

必要なもの: [gcloud CLI](https://cloud.google.com/sdk/docs/install)、Git、Go（1.21 以上なら、必要な 1.26 が自動で取得される）。

リポジトリを取得し、以降のコマンドはすべてこのフォルダで実行する。

```powershell
git clone https://github.com/CHIPMUNK-T0T/Google-Audio-News.git
cd Google-Audio-News
```

変数を設定する。PowerShell を開き直したら、もう一度実行する。

```powershell
$PROJECT_ID = "your-project-id"  # これから作るプロジェクトの ID。世界で一意、小文字・数字・ハイフンで6〜30文字、先頭は英字
$REGION = "asia-northeast1"
$REPO = "news"
$JOB = "news-uploader"
$SA = "news-uploader@${PROJECT_ID}.iam.gserviceaccount.com"
$IMAGE = "${REGION}-docker.pkg.dev/${PROJECT_ID}/${REPO}/uploader:latest"
$SPREADSHEET_ID = "1HVK6VuGrOdCBqnh4L8oD16sda53OQLvTxhKICVQ7Um4"
```

## 1. プロジェクトと課金

このジョブ専用のプロジェクトを新しく作る。`gen-lang-client-` で始まるプロジェクトは Google AI Studio が自動で作ったもので、使わない。Gemini API の無料枠は、請求先アカウントを紐付けていないプロジェクトにしか適用されないため、紐付けるとそのプロジェクトの Gemini API キーの利用が有料になる。

Cloud Run、Secret Manager、Artifact Registry などは、請求先アカウントを紐付けないと有効にできない。

最初に、gcloud を個人の Google アカウント（AI Pro を契約しているアカウント）でログインさせる。`gcloud auth list` で、`*` が付いているアカウントが今使われているもの。

```powershell
gcloud auth login
gcloud auth list
gcloud projects create $PROJECT_ID "--name=Google Audio News"
gcloud billing accounts list
gcloud billing projects link $PROJECT_ID --billing-account=請求先アカウントID
gcloud billing projects describe $PROJECT_ID
```

`gcloud billing accounts list` の `ACCOUNT_ID`（`XXXXXX-XXXXXX-XXXXXX` の形）を `--billing-account` に指定する。最後のコマンドで `billingEnabled: true` と表示されればよい。

- 予算アラートを設定する（例: $1）。アラートは通知だけで、課金は止まらない。
- 任意: [Google Developer Program](https://developers.google.com/program) で AI Pro 特典の Google Cloud クレジット（月 $10）を紐付けておくと、無料枠を超えたときの保険になる。

```powershell
gcloud config set project $PROJECT_ID
gcloud services enable run.googleapis.com cloudscheduler.googleapis.com secretmanager.googleapis.com artifactregistry.googleapis.com cloudbuild.googleapis.com sheets.googleapis.com youtube.googleapis.com texttospeech.googleapis.com
```

`texttospeech` は `TTS_PROVIDER=google` に切り替えるときのためのもの。有効にするだけなら料金はかからない。`gcloud services list --enabled` で、8つとも有効になったか確認できる。

## 2. サービスアカウントとスプレッドシート

```powershell
gcloud iam service-accounts create news-uploader "--display-name=News uploader"
echo $SA
```

スプレッドシート `daily_news_queue` を開き、「共有」で上に表示されたアドレスを **編集者** として追加する。

## 3. Fish Audio の API キー

[Fish Audio](https://fish.audio/) で API キーを発行し、Secret Manager に登録する。

```powershell
Set-Content -Path secret.txt -Value 'FishのAPIキー' -NoNewline -Encoding ascii
gcloud secrets create fish-api-key --data-file=secret.txt
Remove-Item secret.txt
```

特定の声を使う場合は、その声のモデル ID を控えておく（手順 7 で `FISH_REFERENCE_ID` に設定する）。

## 4. YouTube の OAuth

1. Google Cloud コンソールの「Google Auth Platform」で次を設定する。
   - 対象: **外部**
   - OAuth クライアントを作成する。種類は **デスクトップ アプリ**。
   - 本番環境にするには、ホームページとプライバシーポリシーの URL が必要。GitHub のリポジトリの Settings → Pages で、Source を「Deploy from a branch」、ブランチを `main`、フォルダを `/docs` にして保存する。`docs/index.md` と `docs/privacy.md` が公開される（`docs/_config.yml` で、ほかの文書は除外している）。
   - 「ブランディング」で次を入力して保存する。アプリ名に Google、Gemini、YouTube などの Google の製品名は入れない。
     - アプリ名、ユーザーサポートメール、デベロッパーの連絡先メール
     - ホームページ: `https://chipmunk-t0t.github.io/Google-Audio-News/`
     - プライバシーポリシー: `https://chipmunk-t0t.github.io/Google-Audio-News/privacy.html`
     - 承認済みドメイン: `chipmunk-t0t.github.io`
   - 「対象」の「アプリを公開」で、公開ステータスを **本番環境** にする。**テスト中に取得したリフレッシュトークンは7日で失効するので、必ず公開してから次の 2. に進む。**
2. リフレッシュトークンを取得する。表示された URL を、YouTube チャンネルを持っているアカウントでログインしたブラウザで開いて承認する。「確認されていないアプリ」の警告が出るので、「詳細」から先に進む。

   ```powershell
   $env:YOUTUBE_CLIENT_ID = "xxx.apps.googleusercontent.com"
   $env:YOUTUBE_CLIENT_SECRET = "yyy"
   go run ./cmd/youtube-auth
   ```

3. 取得した値を Secret Manager に登録する。

   ```powershell
   Set-Content -Path secret.txt -Value 'クライアントシークレット' -NoNewline -Encoding ascii
   gcloud secrets create youtube-client-secret --data-file=secret.txt
   Set-Content -Path secret.txt -Value 'リフレッシュトークン' -NoNewline -Encoding ascii
   gcloud secrets create youtube-refresh-token --data-file=secret.txt
   Remove-Item secret.txt
   ```

Secret Manager の無料枠は、有効なバージョン6個まで。値を更新するときは `gcloud secrets versions add 名前 --data-file=secret.txt` を使い、古いバージョンは破棄（destroy）する。

```powershell
foreach ($s in "fish-api-key", "youtube-client-secret", "youtube-refresh-token") {
  gcloud secrets add-iam-policy-binding $s "--member=serviceAccount:$SA" --role=roles/secretmanager.secretAccessor
}
```

## 5. ローカルで試す（任意）

シートの読み取りと音声・動画の生成だけを行う。YouTube へのアップロードとシートの更新はしない。ffmpeg をインストールし、PATH に通しておく必要がある。

```powershell
gcloud auth application-default login "--scopes=https://www.googleapis.com/auth/spreadsheets,https://www.googleapis.com/auth/cloud-platform"
gcloud auth application-default set-quota-project $PROJECT_ID

$env:SPREADSHEET_ID = $SPREADSHEET_ID
$env:FISH_API_KEY = "FishのAPIキー"
$env:DRY_RUN = "true"
go run ./cmd/uploader
# 生成物のパスはログに表示される
Remove-Item Env:FISH_API_KEY, Env:DRY_RUN
```

## 6. イメージのビルド

2024年6月以降に作ったプロジェクトでは、Cloud Build は Compute Engine の既定のサービスアカウント（`プロジェクト番号-compute@developer.gserviceaccount.com`）でビルドする。このアカウントは Compute Engine API を有効にしたときに作られるので、先に有効にする（VM を作らなければ料金はかからない）。また、このアカウントには Cloud Build 用のロールが付いていないので、`roles/cloudbuild.builds.builder` を付与する。

```powershell
gcloud services enable compute.googleapis.com
$PROJECT_NUMBER = gcloud projects describe $PROJECT_ID "--format=value(projectNumber)"
gcloud projects add-iam-policy-binding $PROJECT_ID "--member=serviceAccount:${PROJECT_NUMBER}-compute@developer.gserviceaccount.com" --role=roles/cloudbuild.builds.builder
```

付与で「サービスアカウントが存在しない」というエラーが出たら、1〜2分待ってからもう一度実行する。

```powershell
gcloud artifacts repositories create $REPO --repository-format=docker "--location=$REGION"
gcloud artifacts repositories set-cleanup-policies $REPO "--location=$REGION" --policy=deploy/ar-cleanup-policy.json --no-dry-run
gcloud builds submit --tag $IMAGE
```

削除ポリシーで最新2個だけを残すので、Artifact Registry の無料枠（0.5 GiB）に収まる。

コードを更新したときは、`git pull` のあとに `gcloud builds submit --tag $IMAGE` だけを実行すればよい。ジョブはイメージをタグ（`latest`）で指定しているので、次の実行から新しいイメージが使われる。

## 7. Cloud Run Job

`xxx.apps.googleusercontent.com` は、手順 4 の OAuth クライアント ID に置き換える。

```powershell
gcloud run jobs deploy $JOB "--image=$IMAGE" "--region=$REGION" "--service-account=$SA" --cpu=1 --memory=1Gi --task-timeout=20m --max-retries=0 "--set-env-vars=SPREADSHEET_ID=$SPREADSHEET_ID,TTS_PROVIDER=fish,YOUTUBE_CLIENT_ID=xxx.apps.googleusercontent.com" "--set-secrets=FISH_API_KEY=fish-api-key:latest,YOUTUBE_CLIENT_SECRET=youtube-client-secret:latest,YOUTUBE_REFRESH_TOKEN=youtube-refresh-token:latest"

# READY の行がある状態で1回動かしてみる
gcloud run jobs execute $JOB "--region=$REGION" --wait
```

声を指定する場合は、`--set-env-vars` の値に `,FISH_REFERENCE_ID=...` を追加する。Cloud Run の `/tmp` はメモリ上にあるので、メモリは 1Gi にしておく（約20分の音声と動画で約40MB。15,000字の原稿でも100MB程度の見込み）。

15,000字近い原稿で20分のタスクタイムアウトを超えた場合は、`--task-timeout` を延ばす。そのときは `STALE_AFTER_MINUTES` もタイムアウトより長くする（短いままだと、処理中の行が別の実行によって ERROR にされる）。

## 8. Cloud Scheduler

```powershell
gcloud run jobs add-iam-policy-binding $JOB "--region=$REGION" "--member=serviceAccount:$SA" --role=roles/run.invoker

gcloud scheduler jobs create http "${JOB}-trigger" "--location=$REGION" "--schedule=*/10 6-8 * * *" --time-zone=Asia/Tokyo "--uri=https://run.googleapis.com/v2/projects/${PROJECT_ID}/locations/${REGION}/jobs/${JOB}:run" --http-method=POST "--oauth-service-account-email=$SA"
```

6:00〜8:50 のあいだ、10分ごとに起動する。READY の行がなければ、ジョブは数秒で終わる。

## 9. Claude の Routine で原稿を書く（任意）

Gemini Spark の代わりに、Claude の Routine（claude.ai/code の定期実行）でニュースを調べて、シートに行を追加する。書き込みには `cmd/queue-add` を使う。

書き込み専用のサービスアカウントを作る。GCP のロールは何も付けない。

```powershell
$WRITER = "sheet-writer@${PROJECT_ID}.iam.gserviceaccount.com"
gcloud iam service-accounts create sheet-writer "--display-name=News queue writer"
echo $WRITER
```

スプレッドシート `daily_news_queue` の「共有」で、表示されたアドレスを **編集者** として追加する。

鍵を作り、base64 にしてクリップボードに入れたら、鍵のファイルはすぐに消す。

```powershell
$KEYFILE = "$env:TEMP\sheet-writer-key.json"
gcloud iam service-accounts keys create $KEYFILE "--iam-account=$WRITER"
[Convert]::ToBase64String([IO.File]::ReadAllBytes($KEYFILE)) | Set-Clipboard
Remove-Item $KEYFILE
```

Claude のクラウド環境の設定（セッションのタイトルバーの環境メニュー → Edit）で、環境変数に `SHEET_WRITER_KEY=<貼り付け>` を追加する。鍵をリポジトリやチャットに貼らない。設定は、次に始めたセッションから使われる。

鍵が漏れたときは、鍵を無効にする（このアカウントが触れるのはこのスプレッドシートだけ）。

```powershell
gcloud iam service-accounts keys list "--iam-account=$WRITER"
gcloud iam service-accounts keys delete <KEY_ID> "--iam-account=$WRITER"
```

Routine は2つあり、どちらも新しいセッションで動く。

| Routine | 時刻（日本時間） | 内容 | `-kind` |
| --- | --- | --- | --- |
| 朝 | 7:30 | 経済ニュース（4,000〜6,000字） | `econ` |
| 夜 | 23:00 | AI ニュース（4,000〜6,000字） | `ai` |

指示文は聞き手の経歴や関心を含むので、このリポジトリには置かず、Routine の設定だけで管理する。指示文には次を必ず入れる。

- 原稿は `/tmp` などリポジトリの外に保存し、まず `go run ./cmd/queue-add -dry-run -kind ... -title ... -script ... -sources ...` で確かめてから、`SPREADSHEET_ID` を付けて本番を実行する。
- 作業ディレクトリにリポジトリがなければ `git clone` する（Routine のセッションにはリポジトリが付いていない）。
- 調べる前に `SPREADSHEET_ID=... go run ./cmd/queue-add -kind ... -history 7` で直近7日の同じ種類の原稿（タイトル、出典のタイトル、本文）を読み、同じ話を繰り返さない。
- `already today's` で止まったら、何もせずに終える（`-force` は使わない）。
- リポジトリのファイルは変更せず、commit も push もしない。

行の id は `<kind>_YYYYMMDD_HHMMSS` になり、同じ日に同じ `-kind` の行がすでにあれば、`queue-add` は追加しない。種類が違えば、同じ日に何行でも追加できる。

夜の行をその夜のうちに動画にするには、Cloud Scheduler を夜も動かす（23:00〜0:50 と 6:00〜8:50）。

```powershell
gcloud scheduler jobs update http "${JOB}-trigger" "--location=$REGION" "--schedule=*/10 0,6-8,23 * * *"
```

## TTS を Google に切り替える

Fish Audio の無料提供が終わったとき（現在の期限は 2026-11-30）や障害時は、次のコマンドで切り替える。

```powershell
gcloud run jobs update $JOB "--region=$REGION" "--update-env-vars=TTS_PROVIDER=google,GOOGLE_TTS_VOICE=ja-JP-Chirp3-HD-Aoede"
```

Chirp 3: HD は月100万字まで無料。声の一覧は Cloud Text-to-Speech のドキュメントを参照する。権限エラーが出た場合は、サービスアカウントに `roles/serviceusage.serviceUsageConsumer` を付与する。

## TTS を Gemini に切り替える

Gemini 3.8 Flash-Lite TTS（`gemini-3.8-flash-lite-tts`）を使う。有料で、1日2本なら月約8〜10ドル（2027年からは約16〜19ドル）。Gemini API の支払いが前払い（Prepay）の場合は、このプロジェクトが紐付いている請求先アカウントに残高を入れておく。残高が0になると、API は 402 エラーを返して止まる。

1. Generative Language API を有効にする。

   ```powershell
   gcloud services enable generativelanguage.googleapis.com
   ```

2. Cloud コンソールの「API とサービス」→「認証情報」で API キーを作り、「API の制限」で Generative Language API だけに絞る。
3. キーを Secret Manager に登録し、ジョブのサービスアカウントが読めるようにする。

   ```powershell
   Set-Content -Path secret.txt -Value 'GeminiのAPIキー' -NoNewline -Encoding ascii
   gcloud secrets create gemini-api-key --data-file=secret.txt
   Remove-Item secret.txt
   gcloud secrets add-iam-policy-binding gemini-api-key "--member=serviceAccount:$SA" --role=roles/secretmanager.secretAccessor
   ```

4. Gemini に対応したイメージをビルドしてから（手順 6 の `gcloud builds submit --tag $IMAGE`）、ジョブを切り替える。

   ```powershell
   gcloud run jobs update $JOB "--region=$REGION" "--update-env-vars=TTS_PROVIDER=gemini" "--update-secrets=GEMINI_API_KEY=gemini-api-key:latest"
   ```

声は `GEMINI_TTS_VOICE` で変えられる（既定は `Achernar`。一覧は Gemini API の Speech generation のドキュメントを参照）。話し方は `GEMINI_TTS_STYLE` で指示する（既定は「大人の色気のあるはきはきとしたナレーション」）。Gemini 3.8 TTS は原稿を一字一句そのまま読むので、話し方の指示は原稿に書かず、この変数で渡す。上位モデルの `gemini-3.8-flash-tts` にする場合は `GEMINI_TTS_MODEL` を設定する（音声出力の料金は Flash-Lite の1.5倍）。

## 環境変数の一覧

| 変数 | 既定値 | 説明 |
| --- | --- | --- |
| `SPREADSHEET_ID` | （必須） | キューのスプレッドシート ID |
| `SHEET_NAME` | `daily_news_queue` | シート（タブ）の名前 |
| `TTS_PROVIDER` | `fish` | `fish`、`google`、`gemini` のどれか |
| `FISH_API_KEY` | — | Fish Audio の API キー（Secret） |
| `FISH_REFERENCE_ID` | 空 | 声のモデル ID。空なら API の既定の声 |
| `FISH_MODEL` | `s2.1-pro-free` | `model` ヘッダーに入れる値 |
| `GOOGLE_TTS_VOICE` | `ja-JP-Chirp3-HD-Aoede` | Google の声 |
| `GOOGLE_TTS_LANGUAGE` | `ja-JP` | Google の言語コード |
| `GEMINI_API_KEY` | — | Gemini API の API キー（Secret） |
| `GEMINI_TTS_MODEL` | `gemini-3.8-flash-lite-tts` | Gemini TTS のモデル |
| `GEMINI_TTS_VOICE` | `Achernar` | Gemini TTS の声（プリセットの名前） |
| `GEMINI_TTS_STYLE` | `大人の色気のあるはきはきとしたナレーション` | Gemini TTS の話し方の指示（`speech_metadata` の `style` として送る） |
| `YOUTUBE_CLIENT_ID` | （必須） | OAuth クライアント ID |
| `YOUTUBE_CLIENT_SECRET` | （必須） | OAuth クライアントシークレット（Secret） |
| `YOUTUBE_REFRESH_TOKEN` | （必須） | リフレッシュトークン（Secret） |
| `YOUTUBE_PRIVACY` | `private` | 公開設定 |
| `YOUTUBE_CATEGORY_ID` | `25` | カテゴリ（ニュースと政治） |
| `BACKGROUND_IMAGE` | `assets/background.png` | 背景画像（16:9）。右上に日付を描く。コンテナ内では `/app/assets/background.png` |
| `WORK_DIR` | `/tmp` | 作業ディレクトリ |
| `MAX_SCRIPT_CHARS` | `14999` | この文字数を超える原稿は処理せず ERROR にする（15,000字未満まで） |
| `MAX_UPLOADS_PER_DAY` | `5` | 1日（日本時間）あたりのアップロード上限 |
| `STALE_AFTER_MINUTES` | `30` | この分数を超えて PROCESSING のままの行を ERROR にする |
| `DRY_RUN` | `false` | `true` なら生成だけ行い、アップロードとシート更新をしない |

`cmd/queue-add` は `SPREADSHEET_ID`、`SHEET_NAME` と、`SHEET_WRITER_KEY`（サービスアカウントの JSON 鍵。そのままか base64）を読む。
