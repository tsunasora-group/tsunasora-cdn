# tsunasora cdn

つなそらグループのサービスを支える、静的ファイル配信基盤です。
配信は **Cloudflare** のCDNと **Backblaze B2** のオブジェクトストレージを
組み合わせたもので、自前のCDN網を運用しているわけではありません。
このリポジトリは、その紹介ページ（`index.html`）、仕様の記録、
アップロードAPI（`api/`）と管理画面（`manage/`、Vite + React SPA）です。

- 紹介ページ: https://cdn.tsunasora.com/
- グループ内向けの基盤です。一般向けの提供は行っていません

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
（`Authorization: Bearer`）です。メタデータはSQLite／MySQL／PostgreSQLに
保存できます（`DATABASE_URL` で切り替え）。詳細は `api/README.md` を参照してください。

## 管理画面とデプロイ

`manage/` はサービス登録・キー発行・アップロード・ファイル一覧を行う
管理画面です。コンテナイメージはCIで
`ghcr.io/tsunasora-group/tsunasora-cdn-api` と
`ghcr.io/tsunasora-group/tsunasora-cdn-ui` に公開されます。
Kubernetesへの最小デプロイメントは `k8s/` にあります
（namespace・api・管理画面・汎用Ingress例・Secret雛形）。
イメージタグはCIがコミットSHAに自動でpinします。
実際のホスト名、認証ゲート、Secretの実値は各自の環境で置き換えてください。
単一ファイルのサンプルは `examples/kubernetes.yaml` も参照してください。

## ライセンス

MIT License（`LICENSE` を参照）。
