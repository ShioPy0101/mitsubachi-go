# Mitsubachi Go

Mitsubachi Drive の音声分割ワーカーです。Ruby が認可したジョブを取得し、FFmpeg で生成した MP3 を Ruby にアップロードします。Ruby が公開直前の利用権限とテナント境界を確認します。

## 起動

- `MITSUBACHI_AI_INTERNAL_SOCKET` に Ruby の AI 内部 API の Unix ソケットの絶対パスを設定します。
- FFmpeg と FFprobe は `PATH` から取得します。`MEDIA_FFMPEG_PATH` と `MEDIA_FFPROBE_PATH` で上書きできます。CI は FFmpeg 4.4 系を使います。
- Ruby に分割ジョブのリース・進捗・完了 API がある環境で `go run ./cmd/audio-worker` を起動します。元音声のローカルパスが双方から読める構成を使います。

ジョブごとの作業ディレクトリを処理後に削除します。Go 側に DB は不要です。停止・ロールバック時は Ruby が返すリースとジョブ進捗を確認してからワーカーを再開してください。

`go test -race ./...` で音声区間、FFmpeg、内部 API クライアントのテストを実行します。

## クラウド文字起こしと補正

Rubyの解析ジョブAPIとGatewayをデプロイしてから、ワーカーに `MITSUBACHI_AI_GATEWAY_URL` を設定します。本番Gatewayには `MITSUBACHI_AI_CLIENT_CERT` と `MITSUBACHI_AI_CLIENT_KEY` の証明書・鍵のファイルパスを指定します。GatewayのURLを設定しない場合は分割ジョブだけを取得します。GoのDBマイグレーションはありません。
