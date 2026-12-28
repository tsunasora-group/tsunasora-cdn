# tsunasora cdn API

サービス登録とファイルアップロードを受け付け、内容ハッシュ（SHA-256全体、64文字）を
識別子として B2 バケット（環境変数 `B2_BUCKET`）の
`<サービス>/<識別子>.<拡張子>` へ保存するAPI。配信は cdn.tsunasora.com。
メタデータはSQLデータベースに保存する。`DATABASE_URL` で切り替える。

| DATABASE_URL | 保存先 |
| --- | --- |
| 未設定 | SQLite（`<DATA_DIR>/cdn.db`、既定 `/data/cdn.db`） |
| `sqlite:///path/to.db` | SQLite |
| `mysql://user:pass@host:3306/dbname` | MySQL |
| `postgres://user:pass@host:5432/dbname` | PostgreSQL |

テーブル（`services`、`files`、`root_files`、`named_files`）は起動時に自動作成される。
`DATABASE_URL` 未設定で旧 `store.json` があれば一度だけ取り込み、
`store.json.imported` にリネームする。

## 認証

- ブラウザ: 認証ゲート（forward-auth）経由（`/api/...`）
- プログラム: `Authorization: Bearer <APIキー>`（`/api/key/...`、ゲートなし）
  - サービスごとのキー: 自サービスのファイル操作のみ
  - 管理者キー: 全操作可。環境変数 `ADMIN_API_KEY` で設定

## エンドポイント

| メソッド | パス | 内容 |
| --- | --- | --- |
| POST | `/api/services` | サービス登録、APIキー発行（管理者のみ、キーは一度だけ表示） |
| GET | `/api/services` | サービス一覧 |
| POST | `/api/services/{service}/key` | APIキー再発行（管理者のみ） |
| POST | `/api/services/{service}/files` | アップロード（multipart `file`、または生ボディ＋`?filename=`）。100MBまで、静的ファイルの拡張子のみ |
| GET | `/api/services/{service}/files` | ファイル一覧 |
| DELETE | `/api/services/{service}/files/{identifier}` | 削除 |
| GET | `/api/bucket/files` | バケット全ファイル一覧（管理者のみ）。名前・サイズ・更新日時・URL・状態（登録済み／ルート／予約／未登録） |
| POST | `/api/root/files` | ルートファイルのアップロード／上書き（管理者のみ）。multipart `file`＋任意で `name` フィールド、または生ボディ＋`?filename=`（`?name=` で明示名）。`cdn.tsunasora.com/<ファイル名>` で配信、`Cache-Control: public, max-age=3600` |
| GET | `/api/root/files` | ルートファイル一覧（管理者のみ） |
| DELETE | `/api/root/files/{name}` | ルートファイルの削除（管理者のみ） |
| POST | `/api/services/{service}/named-files` | 名前指定ファイルのアップロード／上書き。`<サービス>/<ファイル名>` で配信、キャッシュ1時間。64文字の16進数名はハッシュ識別子と衝突するため不可 |
| POST | `/api/services/{service}/named-files/bind` | ハッシュファイルへのバインド。再バインドで差し替え、バインド中の実体は削除不可（409） |
| GET | `/api/services/{service}/named-files` | 名前指定ファイル一覧（バインド先情報付き） |
| DELETE | `/api/services/{service}/named-files/{name}` | 名前指定ファイルの削除 |
| GET | `/healthz` | ヘルスチェック |

プログラムからは `/api/key/...` を使う。同じ内容の再アップロードは同じURLを返す。
ルートファイルは全サービス共通の素材（logo.png等）向けで、サービスごとの
APIキーでは操作できない（管理者キーまたは認証ゲート経由のみ）。
