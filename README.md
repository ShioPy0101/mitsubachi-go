# Mitsubachi Go

Mitsubachi Drive の音声分割ワーカーです。Ruby が認可したジョブを取得し、FFmpeg で生成した MP3 を Ruby にアップロードします。Ruby が公開直前の利用権限とテナント境界を確認します。

## 起動

- `MITSUBACHI_AI_INTERNAL_SOCKET` に Ruby の AI 内部 API の Unix ソケットの絶対パスを設定します。
- FFmpeg と FFprobe は `PATH` から取得します。`MEDIA_FFMPEG_PATH` と `MEDIA_FFPROBE_PATH` で上書きできます。CI は FFmpeg 4.4 系を使います。
- Ruby に分割ジョブのリース・進捗・完了 API がある環境で `go run ./cmd/audio-worker` を起動します。元音声のローカルパスが双方から読める構成を使います。

ジョブごとの作業ディレクトリを処理後に削除します。Go 側に DB は不要です。停止・ロールバック時は Ruby が返すリースとジョブ進捗を確認してからワーカーを再開してください。

`go test -race ./...` で音声区間、FFmpeg、内部 API クライアントのテストを実行します。

## クラウド文字起こしと補正

Rubyの解析ジョブAPIとGatewayを先にデプロイします。本番の音声Workerには、`MITSUBACHI_AI_GATEWAY_URL` にGatewayのHTTPSオリジン、`MITSUBACHI_AI_GATEWAY_TOKEN` にGatewayのWorkers Secretと同じ64文字の小文字16進トークンを設定します。Infraの `ai configure` で音声Worker専用の環境ファイルに設定し、systemdサービスを再起動します。GatewayのURLを省略すると、分割ジョブだけを取得します。

本番リクエストはBearer認証と通常のHTTPSサーバー証明書検証を使い、リダイレクトを追いません。認証拒否はAI監査に `gateway_authentication_failed` と記録され、自動再試行の対象外です。認証エラー発生時はGatewayの許可IPと両側のトークン設定を確認し、復旧後に対象ジョブを手動で再実行してください。DevKitは引き続き `http://127.0.0.1:8787` と `DEVKIT_GATEWAY_TOKEN` を使います。

### AI素材整理の全体補正

Railsの既存マイグレーションと対応するRails・Gatewayの変更を反映してから、
音声Workerに `MITSUBACHI_AI_DATABASE_URL` としてRailsのprimary PostgreSQLへのURLを設定します。
本番でURLを設定する場合は音声Workerの非公開の環境ファイルを使用します。
Workerは起動時にGo内の全体補正用マイグレーションを適用し、以後そのテーブルと履歴を管理します。
Railsのスキーマダンプには全体補正用テーブルを含めません。
DevKitの `lx pm start --ai` では、同じ開発DBのURLを音声Workerに渡します。

全体補正は、Geminiを有効にしたAI素材整理を新しく登録した場合に実行します。
従来のジョブを自動実行することはありません。
前段階の結果とは別に候補と根拠を保存し、Railsが同じ元音声・素材に対応していることを
再確認した上で、ファイル名・フォルダ名・元音声の移動を一つのDBトランザクションで反映します。
元音声のDrive ID・ストレージキー・バイト列は維持されます。
結果の反映が一時的に失敗した場合は、進捗パネルの「全体補正を再試行」で保存済みの案を再利用します。
500 KiB程度を超える入力は切り詰めずに失敗として扱い、既存素材への変更は行いません。

### Gatewayの上限と監査

管理側で指定された上限はGoからGatewayへ転送されます。Gatewayを先に配備してからワーカーを更新してください。設定値が未指定の場合はGatewayの既定値を使います。開発用Gatewayでは既存のDevKitトークンで設定値を署名します。外部提供元のリクエスト情報と失敗元は、Rubyの専用AI監査APIに引き継ぎます。

### 全体補正の予約とリース

| 全体補正 | 区間の要約予約 | 次に起こること |
| --- | --- | --- |
| 前提区間を待機 | `reserved` | 前提区間の失敗や待機期限で終了 |
| 推論中・反映中 | `reserved` | 各推論呼び出し前に有効なリースを更新し、反映にも同じトークンを使用 |
| 提供元の毎分上限で短時間の再試行待ち | `reserved` | 上限付きの既存再試行を継続 |
| 未実行が確定した失敗 | `released` | 手動の再試行時にRailsが利用枠を再確認 |
| 一部実行済み・結果不明・実行リース切れ | `unknown` | 既存の集計に計上し、新規予約を取ってから手動で再試行 |
| 反映完了 | `consumed` | Railsがファイル更新と予約精算を同じトランザクションで確定 |

Goの終端更新は区間の要約状態・予約精算・監査イベントまで同じSQL文で確定します。
失効したトークンではリース更新、チェックポイント保存、結果反映ができません。
通信断で外部推論の結果が確認できない場合は利用量を保留計上します。
