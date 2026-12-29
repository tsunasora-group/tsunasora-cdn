# tsunasora cdn

静的ファイル配信のための、セルフホスト可能な小さな基盤です。
配信は **Cloudflare** のCDNと **Backblaze B2** のオブジェクトストレージを
組み合わせたもので、自前のCDN網を運用するものではありません。
このリポジトリには、紹介ページ（`index.html`）、アップロードAPI（`api/`）、
管理画面（`manage/`、Vite + React SPA）、Kubernetes向けの最小manifest（`k8s/`）
が含まれます。つなそらグループでの運用例は https://cdn.tsunasora.com/ です。

## URL形式

```
https://cdn.tsunasora.com/<サービス>/<識別子>.<拡張子>
```

- `<サービス>`: アップロード元のサービス名
- `<識別子>`: ファイル内容のハッシュ（SHA-256全体、64文字）
- `<拡張子>`: 元ファイルの拡張子

内容で識別子が決まるため、同じ内容のファイルは同じURLになります。
同じサービス内では重複アップロードしても保存は1つにまとまります（重複排除）。
内容が変われば識別子も変わるので、URLは不変として扱えます
（`Cache-Control: public, max-age=31536000, immutable`）。

## 仕組み

1. ファイルは Backblaze B2 のバケットに `<サービス>/<識別子>.<拡張子>` で保存されます
2. `cdn.tsunasora.com` は Cloudflare 経由でそのバケットを配信します
   （Transform Ruleでバケットのパスへ書き換え、Cache Ruleでキャッシュ）
3. Cloudflare と Backblaze の Bandwidth Alliance により、
   B2からCloudflareへの転送量課金は発生しません

Backblaze公式にも同じ構成の手順が公開されています:
[Deliver Public Backblaze B2 Content Through Cloudflare CDN](https://www.backblaze.com/docs/cloud-storage-deliver-public-backblaze-b2-content-through-cloudflare-cdn)

## ルートファイル

全サービス共通のファイルは、ファイル名そのままでルート直下から配信できます。

```
https://cdn.tsunasora.com/<ファイル名>
```

`logo.png` や `favicon.ico` のような共通素材向けです。管理画面の
「ルートファイル」からアップロードでき、同名で上書きできます。
名前が固定で内容が変わりうるため、キャッシュは
`Cache-Control: public, max-age=3600` です。操作できるのは管理者のみで、
サービスごとのAPIキーでは扱えません。紹介ページ（`index.html`）も
ルートファイルとして更新できます。

サービス名に使えるのは英小文字・数字・ハイフンのみで、
ルートファイルと衝突する名前は登録できません。

## API

`api/` に、サービス登録とアップロードを受け付けるGo製APIがあります。
アップロード時に内容ハッシュで識別子を付け、B2へ保存してURLを返します。

- `POST /api/services` — サービス登録、APIキー発行（管理者のみ）
- `POST /api/services/{service}/files` — アップロード（100MBまで、静的ファイルの拡張子のみ）
- `GET /api/services/{service}/files` — ファイル一覧
- `DELETE /api/services/{service}/files/{identifier}` — 削除
- `GET /api/bucket/files` — バケット全ファイル一覧（管理者のみ）
- `POST /api/root/files` — ルートファイルのアップロード／上書き（管理者のみ）
- `GET /api/root/files` — ルートファイル一覧（管理者のみ）
- `DELETE /api/root/files/{name}` — ルートファイルの削除（管理者のみ）
- `POST /api/services/{service}/named-files` — 名前指定ファイルのアップロード／上書き
- `POST /api/purge` — Cloudflareキャッシュパージ（管理者のみ、要CF_API_TOKEN/CF_ZONE_ID。ルート／名前指定の変更時は自動パージ）
- 削除時はパージも試み、確認できない場合（トークン未設定・失敗）は「パージ未確認」として残る。`GET /api/purge-pending` 一覧、`POST /api/purge-pending/retry` 再試行、`POST /api/purge-pending/force-delete` 完全削除（いずれも管理者のみ）。管理画面ではチェックボックスで一括削除・一括パージできる
- `POST /api/services/{service}/named-files/bind` — アップロード済みハッシュファイルへのバインド（`{"name":"logo.png","identifier":"<64桁>"}`、再バインドで差し替え）
- `GET /api/services/{service}/named-files` — 名前指定ファイル一覧
- `DELETE /api/services/{service}/named-files/{name}` — 名前指定ファイルの削除

名前指定ファイルは `<サービス>/<ファイル名>` で配信される固定名ファイルで、
ハッシュ識別子とは別に扱われます（キャッシュは1時間）。

認証は、管理画面の認証ゲート経由か、サービスごと／管理者のAPIキー
（`Authorization: Bearer`、`/api/key/...`）です。

> **警告（認証ゲート必須）**: ブラウザ向けの `/api/...` は、forward-auth等の
> 認証ゲートが付与する `X-Auth-Request-User` / `X-Auth-Request-Email`
> ヘッダーを信頼する設計です。ゲートなしで `/api/...` を公開すると、
> 誰でもヘッダーを付けるだけで無認証で管理者権限になってしまいます。
> 管理画面と `/api/...` は必ず oauth2-proxy 等の認証ゲートの後ろに置き、
> ゲート側で外部から来た同名ヘッダーを上書き・除去してください。
> APIキーで直接公開してよいのは `/api/key/...` のみです。メタデータはSQLite／MySQL／PostgreSQLに
保存できます（`DATABASE_URL` で切り替え）。詳細は `api/README.md` を参照してください。

## 管理画面とデプロイ

`manage/` はサービス登録・キー発行・アップロード・ファイル一覧を行う
管理画面です。コンテナイメージはCIで
`ghcr.io/tsunasora-group/tsunasora-cdn-api` と
`ghcr.io/tsunasora-group/tsunasora-cdn-ui` に公開され、誰でもpullできます。
Kubernetesへの最小デプロイメントは `k8s/` にあります
（namespace・api・管理画面・汎用Ingress例・Secret雛形）。
イメージタグはCIがコミットSHAに自動でpinします。
単一ファイルのサンプルは `examples/kubernetes.yaml` も参照してください。

## セルフホスト手順

### 前提

- Backblaze B2 のアカウントとバケット
- Cloudflare で管理するドメイン（ゾーン）
- Kubernetes クラスタ（`kubectl` が使えること）
- 管理画面の前段に置く認証ゲート（oauth2-proxy 等の forward-auth）

### 1. Backblaze B2 の準備

1. B2 でバケットを作成する（配信対象なので、ファイルは公開読み取り前提です）
2. そのバケットに限定したアプリケーションキーを発行する
   （keyID と applicationKey を控える）
3. バケットの S3互換エンドポイントとリージョンを確認する
   （例: `s3.us-west-004.backblazeb2.com` / `us-west-004`）

### 2. Cloudflare の設定

配信ホスト（例: `cdn.example.com`）を Cloudflare 経由で B2 バケットへ
向ける構成にします。概要は次の通りです。詳細は Backblaze 公式の
[Deliver Public Backblaze B2 Content Through Cloudflare CDN](https://www.backblaze.com/docs/cloud-storage-deliver-public-backblaze-b2-content-through-cloudflare-cdn)
も参照してください。

1. 配信ホストのDNSレコードを作成し、Cloudflare のプロキシ（オレンジクラウド）を有効にする
2. Transform Rule（URL書き換え）で、リクエストパスを
   バケットのパス（`/<バケット名>/<サービス>/<識別子>.<拡張子>` 等）へ書き換える
3. Cache Rule で配信ホストのキャッシュを有効にする
   （ハッシュURLは不変なので長期キャッシュ、ルート／名前指定ファイルは短め）
4. 任意: APIからのキャッシュパージを使う場合は、対象ゾーンに限定した
   Cloudflare APIトークン（キャッシュパージ権限）とゾーンIDを用意する

### 3. Kubernetes へのデプロイ

`k8s/` は kustomize base です。そのまま適用することも、自分の overlay から
remote base として参照してホスト名・認証ゲート・Secret参照を上書きすることも
できます。namespace の既定は `example-cdn` です。

1. Secret を作成する（`k8s/secret.example.yaml` が雛形。実値はコミットしない）

   ```sh
   kubectl create namespace example-cdn
   kubectl -n example-cdn create secret generic cdn-secrets \
     --from-literal=b2-key-id=<B2のkeyID> \
     --from-literal=b2-application-key=<B2のapplicationKey> \
     --from-literal=b2-bucket=<バケット名> \
     --from-literal=admin-api-key=<十分に長いランダム文字列>
   ```

   任意で `database-url`（未設定ならSQLite）、`cf-api-token`、`cf-zone-id`
   も同じ Secret に追加できます。

2. `k8s/api.yaml` の `CDN_BASE_URL`（配信ホストのURL）、`B2_ENDPOINT`、
   `B2_REGION` を自分の環境に合わせて書き換える
   （overlay のパッチで上書きしてもよい）
3. 適用する

   ```sh
   kubectl apply -k k8s/
   ```

   イメージは GHCR から pull されます（`imagePullSecrets` は不要です）。

4. Ingress と認証ゲートを用意する

   `k8s/ingress.example.yaml` は汎用例です。ホスト名を自分のものに置き換え、
   **管理画面（`/`）と `/api/...` は必ず認証ゲート（oauth2-proxy 等）の
   後ろに置いてください**。ゲートなしで公開すると無認証で管理者権限に
   なります（上記の警告参照）。直接公開してよいのは、APIキー認証の
   `/api/key/...` のみです。

### 4. 動作確認

1. 認証ゲート越しに管理画面を開き、サービスを登録してAPIキーを発行する
2. 管理画面かAPIでファイルをアップロードし、返ってきたURL
   （`https://<配信ホスト>/<サービス>/<識別子>.<拡張子>`）で取得できることを確認する

## ライセンス

MIT License（`LICENSE` を参照）。
