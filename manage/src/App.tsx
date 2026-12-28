import { useCallback, useEffect, useRef, useState } from "react";

type Service = { name: string; fileCount: number; createdAt: string };
type RootFile = {
  name: string;
  boundIdentifier?: string;
  boundOriginalName?: string;
  originalName: string;
  size: number;
  contentType: string;
  url: string;
  createdAt: string;
  updatedAt: string;
};
type PurgePending = {
  url: string;
  path: string;
  kind: string;
  service?: string;
  name: string;
  deletedAt: string;
  lastError?: string;
};
type FileMeta = {
  identifier: string;
  ext: string;
  originalName: string;
  size: number;
  contentType: string;
  url: string;
  createdAt: string;
};

async function api<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, init);
  const text = await res.text();
  let data: Record<string, unknown> = {};
  try {
    data = text ? (JSON.parse(text) as Record<string, unknown>) : {};
  } catch {
    // Non-JSON response (e.g. an HTML error page): surface a plain error
    // instead of crashing the page.
    throw new Error(`サーバーから不正な応答がありました (${res.status})`);
  }
  if (!res.ok) {
    throw new Error(typeof data.error === "string" ? data.error : `エラー (${res.status})`);
  }
  return data as T;
}

function truncateHash(hash: string, max = 16) {
  return hash.length > max ? `${hash.slice(0, max)}…` : hash;
}

function formatSize(n: number) {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

export default function App() {
  const [services, setServices] = useState<Service[]>([]);
  const [selected, setSelected] = useState("");
  const [files, setFiles] = useState<FileMeta[]>([]);
  const [newName, setNewName] = useState("");
  const [issuedKey, setIssuedKey] = useState("");
  const [error, setError] = useState("");
  const [dragging, setDragging] = useState(false);
  const [busy, setBusy] = useState(false);
  const fileInput = useRef<HTMLInputElement>(null);
  const [rootFiles, setRootFiles] = useState<RootFile[]>([]);
  const [rootName, setRootName] = useState("");
  const [rootDragging, setRootDragging] = useState(false);
  const rootFileInput = useRef<HTMLInputElement>(null);
  const [namedFiles, setNamedFiles] = useState<RootFile[]>([]);
  const [view, setView] = useState<"services" | "files" | "bind" | "root" | "pending">("files");
  const [selFiles, setSelFiles] = useState<Set<string>>(new Set());
  const [selNamed, setSelNamed] = useState<Set<string>>(new Set());
  const [selRoot, setSelRoot] = useState<Set<string>>(new Set());
  const [selPending, setSelPending] = useState<Set<string>>(new Set());
  const [pending, setPending] = useState<PurgePending[]>([]);
  const [purgeConfigured, setPurgeConfigured] = useState(true);
  const [menuOpen, setMenuOpen] = useState(false);
  const [bindName, setBindName] = useState("");
  const [bindTarget, setBindTarget] = useState("");
  const [namedName, setNamedName] = useState("");
  const namedFileInput = useRef<HTMLInputElement>(null);

  const loadServices = useCallback(async () => {
    const data = await api<{ services: Service[] }>("/api/services");
    const list = Array.isArray(data.services) ? data.services : [];
    setServices(list);
    setSelected((prev) => prev || (list[0]?.name ?? ""));
  }, []);

  const loadFiles = useCallback(async (service: string) => {
    if (!service) {
      setFiles([]);
      return;
    }
    const data = await api<{ files: FileMeta[] }>(`/api/services/${service}/files`);
    setFiles(Array.isArray(data.files) ? data.files : []);
  }, []);

  useEffect(() => {
    loadServices().catch((e: Error) => setError(e.message));
  }, [loadServices]);
  useEffect(() => {
    loadFiles(selected).catch((e: Error) => setError(e.message));
  }, [selected, loadFiles]);

  const loadRootFiles = useCallback(async () => {
    const data = await api<{ files: RootFile[] }>("/api/root/files");
    setRootFiles(Array.isArray(data.files) ? data.files : []);
  }, []);
  useEffect(() => {
    loadRootFiles().catch((e: Error) => setError(e.message));
  }, [loadRootFiles]);

  const loadNamedFiles = useCallback(async (service: string) => {
    if (!service) {
      setNamedFiles([]);
      return;
    }
    const data = await api<{ files: RootFile[] }>(`/api/services/${service}/named-files`);
    setNamedFiles(Array.isArray(data.files) ? data.files : []);
  }, []);
  useEffect(() => {
    loadNamedFiles(selected).catch((e: Error) => setError(e.message));
  }, [selected, loadNamedFiles]);

  const loadPending = useCallback(async () => {
    const data = await api<{ items: PurgePending[]; purgeConfigured: boolean }>("/api/purge-pending");
    setPending(Array.isArray(data.items) ? data.items : []);
    setPurgeConfigured(data.purgeConfigured !== false);
  }, []);
  useEffect(() => {
    loadPending().catch(() => undefined);
  }, [loadPending]);

  function toggle(setter: React.Dispatch<React.SetStateAction<Set<string>>>, key: string) {
    setter((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }
  function toggleAll(
    setter: React.Dispatch<React.SetStateAction<Set<string>>>,
    keys: string[],
    current: Set<string>,
  ) {
    setter(current.size === keys.length ? new Set() : new Set(keys));
  }

  async function bulkDelete(kind: "files" | "named" | "root") {
    const targets =
      kind === "files"
        ? files.filter((f) => selFiles.has(f.identifier))
        : kind === "named"
          ? namedFiles.filter((f) => selNamed.has(f.name))
          : rootFiles.filter((f) => selRoot.has(f.name));
    if (targets.length === 0) return;
    if (!confirm(`選択した${targets.length}件を削除しますか。配信URLも使えなくなります。`)) return;
    setError("");
    setNotice("");
    setBusy(true);
    let pendingCount = 0;
    const failures: string[] = [];
    try {
      for (const t of targets) {
        try {
          const path =
            kind === "files"
              ? `/api/services/${selected}/files/${(t as FileMeta).identifier}`
              : kind === "named"
                ? `/api/services/${selected}/named-files/${encodeURIComponent((t as RootFile).name)}`
                : `/api/root/files/${encodeURIComponent((t as RootFile).name)}`;
          const res = await api<{ purgePending?: boolean }>(path, { method: "DELETE" });
          if (res.purgePending) pendingCount++;
        } catch (e) {
          failures.push((e as Error).message);
        }
      }
      if (kind === "files") {
        setSelFiles(new Set());
        await loadFiles(selected);
        await loadServices();
      } else if (kind === "named") {
        setSelNamed(new Set());
        await loadNamedFiles(selected);
      } else {
        setSelRoot(new Set());
        await loadRootFiles();
      }
      await loadPending();
      if (failures.length > 0) setError(failures.join(" / "));
      else if (pendingCount > 0)
        setNotice(
          `${targets.length}件を削除しました。うち${pendingCount}件はパージを確認できないため「パージ未確認」に残っています。`,
        );
      else setNotice(`${targets.length}件を削除し、パージも確認しました。`);
    } finally {
      setBusy(false);
    }
  }

  async function bulkPurge(urls: string[]) {
    if (urls.length === 0) return;
    setError("");
    setNotice("");
    setBusy(true);
    try {
      await api("/api/purge", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ urls }),
      });
      setNotice(`${urls.length}件のキャッシュをパージしました。`);
      await loadPending();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  async function retryPending(urls: string[]) {
    setError("");
    setNotice("");
    setBusy(true);
    try {
      const data = await api<{ purged: string[] }>("/api/purge-pending/retry", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ urls }),
      });
      setSelPending(new Set());
      setNotice(`${data.purged.length}件のパージを確認しました。`);
      await loadPending();
    } catch (e) {
      setError((e as Error).message);
      await loadPending().catch(() => undefined);
    } finally {
      setBusy(false);
    }
  }

  async function forceDeletePending(urls: string[]) {
    if (urls.length === 0) return;
    if (!confirm(`選択した${urls.length}件を完全削除しますか。パージ未確認のままリストから消えます。`)) return;
    setError("");
    setNotice("");
    setBusy(true);
    try {
      await api("/api/purge-pending/force-delete", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ urls }),
      });
      setSelPending(new Set());
      setNotice(`${urls.length}件を完全削除しました。`);
      await loadPending();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  function bulkBar(kind: "files" | "named" | "root", count: number, urls: string[]) {
    if (count === 0) return null;
    return (
      <div className="row bulk-bar" role="toolbar" aria-label="一括操作">
        <span>{count}件選択中</span>
        <button className="button danger" disabled={busy} onClick={() => void bulkDelete(kind)}>
          一括削除
        </button>
        <button className="button secondary" disabled={busy} onClick={() => void bulkPurge(urls)}>
          一括パージ
        </button>
      </div>
    );
  }

  async function register() {
    setError("");
    setBusy(true);
    try {
      const data = await api<{ name: string; apiKey: string }>("/api/services", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: newName.trim() }),
      });
      setIssuedKey(data.apiKey);
      setNewName("");
      setSelected(data.name);
      await loadServices();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  async function reissue() {
    if (!selected || !confirm(`${selected} のAPIキーを再発行しますか。古いキーは無効になります。`)) return;
    setError("");
    setBusy(true);
    try {
      const data = await api<{ apiKey: string }>(`/api/services/${selected}/key`, { method: "POST" });
      setIssuedKey(data.apiKey);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  async function upload(list: FileList | File[]) {
    if (!selected) {
      setError("先にサービスを選択してください");
      return;
    }
    setError("");
    setBusy(true);
    try {
      for (const file of Array.from(list)) {
        const form = new FormData();
        form.append("file", file);
        await api(`/api/services/${selected}/files`, { method: "POST", body: form });
      }
      await loadFiles(selected);
      await loadServices();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  async function remove(file: FileMeta) {
    if (!confirm(`${file.originalName} を削除しますか。配信URLも使えなくなります。`)) return;
    setError("");
    try {
      const res = await api<{ purgePending?: boolean }>(
        `/api/services/${selected}/files/${file.identifier}`,
        { method: "DELETE" },
      );
      if (res.purgePending) setNotice("削除しましたが、パージを確認できないため「パージ未確認」に残っています。");
      await loadPending().catch(() => undefined);
      await loadFiles(selected);
      await loadServices();
    } catch (e) {
      setError((e as Error).message);
    }
  }

  async function uploadRoot(list: FileList | File[]) {
    const files = Array.from(list);
    if (files.length === 0) return;
    if (rootName.trim() && files.length > 1) {
      setError("ファイル名を指定する場合は1ファイルだけ選択してください");
      return;
    }
    setError("");
    setBusy(true);
    try {
      for (const file of files) {
        const form = new FormData();
        form.append("file", file);
        if (rootName.trim()) form.append("name", rootName.trim());
        await api("/api/root/files", { method: "POST", body: form });
      }
      setRootName("");
      await loadRootFiles();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  async function uploadNamed(list: FileList | File[]) {
    if (!selected) {
      setError("先にサービスを選択してください");
      return;
    }
    const files = Array.from(list);
    if (files.length === 0) return;
    if (namedName.trim() && files.length > 1) {
      setError("ファイル名を指定する場合は1ファイルだけ選択してください");
      return;
    }
    setError("");
    setBusy(true);
    try {
      for (const file of files) {
        const form = new FormData();
        form.append("file", file);
        if (namedName.trim()) form.append("name", namedName.trim());
        await api(`/api/services/${selected}/named-files`, { method: "POST", body: form });
      }
      setNamedName("");
      await loadNamedFiles(selected);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  async function removeNamed(file: RootFile) {
    if (!confirm(`${file.name} を削除しますか。配信URLも使えなくなります。`)) return;
    setError("");
    try {
      const res = await api<{ purgePending?: boolean }>(
        `/api/services/${selected}/named-files/${encodeURIComponent(file.name)}`,
        { method: "DELETE" },
      );
      if (res.purgePending) setNotice("削除しましたが、パージを確認できないため「パージ未確認」に残っています。");
      await loadPending().catch(() => undefined);
      await loadNamedFiles(selected);
    } catch (e) {
      setError((e as Error).message);
    }
  }

  async function bind() {
    if (!selected || !bindName.trim() || !bindTarget) return;
    setError("");
    setBusy(true);
    try {
      await api(`/api/services/${selected}/named-files/bind`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: bindName.trim(), identifier: bindTarget }),
      });
      setBindName("");
      await loadNamedFiles(selected);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  const [notice, setNotice] = useState("");
  async function purge(url: string) {
    setError("");
    setNotice("");
    try {
      await api("/api/purge", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ urls: [url] }),
      });
      setNotice(`キャッシュをパージしました: ${url}`);
    } catch (e) {
      setError((e as Error).message);
    }
  }

  async function removeRoot(file: RootFile) {
    if (!confirm(`${file.name} を削除しますか。配信URLも使えなくなります。`)) return;
    setError("");
    try {
      const res = await api<{ purgePending?: boolean }>(
        `/api/root/files/${encodeURIComponent(file.name)}`,
        { method: "DELETE" },
      );
      if (res.purgePending) setNotice("削除しましたが、パージを確認できないため「パージ未確認」に残っています。");
      await loadPending().catch(() => undefined);
      await loadRootFiles();
    } catch (e) {
      setError((e as Error).message);
    }
  }

  const nav = [
    { id: "services", label: "サービス" },
    { id: "files", label: "ファイル" },
    { id: "bind", label: "名前指定・バインド" },
    { id: "root", label: "ルートファイル" },
    { id: "pending", label: `パージ未確認${pending.length > 0 ? `（${pending.length}件）` : ""}` },
  ] as const;

  return (
    <div className="layout">
      <header className="topbar">
        <button
          className="hamburger"
          aria-label="メニュー"
          aria-expanded={menuOpen}
          onClick={() => setMenuOpen((v) => !v)}
        >
          <span />
          <span />
          <span />
        </button>
        <span className="topbar-title">cdn 管理画面</span>
      </header>
      <aside className={`sidebar${menuOpen ? " open" : ""}`}>
        <h1 className="sidebar-title">cdn 管理画面</h1>
        <nav>
          {nav.map((item) => (
            <button
              key={item.id}
              className="nav-item"
              aria-current={view === item.id ? "page" : undefined}
              onClick={() => {
                setView(item.id);
                setMenuOpen(false);
              }}
            >
              {item.label}
            </button>
          ))}
        </nav>
        <div className="sidebar-services">
          <p className="sidebar-label">サービス</p>
          {services.length === 0 && <span>まだ登録がありません。</span>}
          {services.map((svc) => (
            <button
              key={svc.name}
              className="nav-item"
              aria-current={selected === svc.name ? "true" : undefined}
              onClick={() => {
                setSelected(svc.name);
                setMenuOpen(false);
              }}
            >
              {svc.name}（{svc.fileCount}件）
            </button>
          ))}
        </div>
      </aside>
      {menuOpen && <div className="backdrop" onClick={() => setMenuOpen(false)} />}
      <main className="container">
      <p className="lead">
        サービスの登録と、ファイルのアップロード・一覧・削除を行います。
        ファイルは内容ハッシュ（SHA-256全体）の識別子で cdn.tsunasora.com から配信されます。名前指定の固定ファイルも置けます。
      </p>

      {notice && (
        <p className="notice" role="status">
          {notice}
        </p>
      )}
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}

      {issuedKey && (
        <section className="panel">
          <h2>APIキー</h2>
          <p>この画面で一度だけ表示されます。</p>
          <div className="key">{issuedKey}</div>
          <div className="row">
            <button className="button secondary" onClick={() => navigator.clipboard.writeText(issuedKey)}>
              コピー
            </button>
            <button className="button secondary" onClick={() => setIssuedKey("")}>
              閉じる
            </button>
          </div>
        </section>
      )}

      {view === "services" && (
      <section className="panel" aria-labelledby="services-title">
        <h2 id="services-title">サービス</h2>
        <div className="row">
          {services.length === 0 && <span>まだ登録がありません。</span>}
          {services.map((s) => (
            <button
              key={s.name}
              className="chip"
              aria-pressed={selected === s.name}
              onClick={() => setSelected(s.name)}
            >
              {s.name}（{s.fileCount}件）
            </button>
          ))}
        </div>
        <div className="row">
          <input
            className="input"
            placeholder="サービス名（英小文字・数字・ハイフン）"
            value={newName}
            onChange={(e) => setNewName(e.target.value)}
          />
          <button className="button" disabled={busy || !newName.trim()} onClick={register}>
            登録してAPIキーを発行
          </button>
          {selected && (
            <button className="button secondary" disabled={busy} onClick={reissue}>
              選択中サービスのAPIキーを再発行
            </button>
          )}
        </div>
      </section>

       )}
      {view === "files" && (
      <>
      <section className="panel" aria-labelledby="upload-title">
        <h2 id="upload-title">アップロード</h2>
        <div
          className={`drop${dragging ? " dragging" : ""}`}
          onDragOver={(e) => {
            e.preventDefault();
            setDragging(true);
          }}
          onDragLeave={() => setDragging(false)}
          onDrop={(e) => {
            e.preventDefault();
            setDragging(false);
            void upload(e.dataTransfer.files);
          }}
          onClick={() => fileInput.current?.click()}
        >
          ここにファイルをドロップ、またはクリックして選択（1ファイル100MBまで）
        </div>
        <input
          ref={fileInput}
          type="file"
          multiple
          hidden
          onChange={(e) => {
            if (e.target.files) void upload(e.target.files);
            e.target.value = "";
          }}
        />
      </section>

      <section className="panel" aria-labelledby="files-title">
        <h2 id="files-title">ファイル一覧{selected ? `（${selected}）` : ""}</h2>
        {bulkBar("files", selFiles.size, files.filter((f) => selFiles.has(f.identifier)).map((f) => f.url))}
        {files.length === 0 ? (
          <p>ファイルがありません。</p>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>
                    <input
                      type="checkbox"
                      aria-label="すべて選択"
                      checked={files.length > 0 && selFiles.size === files.length}
                      onChange={() => toggleAll(setSelFiles, files.map((f) => f.identifier), selFiles)}
                    />
                  </th>
                  <th>元のファイル名</th>
                  <th>配信URL</th>
                  <th>サイズ</th>
                  <th>登録日時</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {files.map((f) => (
                  <tr key={f.identifier}>
                    <td>
                      <input
                        type="checkbox"
                        aria-label={`${f.originalName} を選択`}
                        checked={selFiles.has(f.identifier)}
                        onChange={() => toggle(setSelFiles, f.identifier)}
                      />
                    </td>
                    <td>{f.originalName}</td>
                    <td>
                      <a href={f.url} target="_blank" rel="noopener noreferrer">
                        {f.url}
                      </a>
                    </td>
                    <td>{formatSize(f.size)}</td>
                    <td>{new Date(f.createdAt).toLocaleString("ja-JP")}</td>
                    <td>
                      <div className="row nowrap">
                        <button className="button secondary" onClick={() => navigator.clipboard.writeText(f.url)}>
                          URLをコピー
                        </button>
                        <button className="button secondary" onClick={() => void purge(f.url)}>
                          パージ
                        </button>
                        <button className="button danger" onClick={() => void remove(f)}>
                          削除
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      </>
      )}
      {view === "bind" && (
      <section className="panel" aria-labelledby="named-title">
        <h2 id="named-title">名前指定ファイル{selected ? `（${selected}）` : ""}</h2>
        <p>
          ハッシュに左右されない固定名で、選択中サービスの配下に置きます
          （cdn.tsunasora.com/{selected || "<サービス>"}/&lt;ファイル名&gt;）。
          同名でアップロードすると上書きされます。
        </p>
        <h3>バインド</h3>
        <p>アップロード済みファイルを指定名にバインドします。差し替えは再バインドで上書きされます。</p>
        <div className="bind-form">
          <input
            className="input"
            placeholder="指定名（例: logo.png）"
            value={bindName}
            onChange={(e) => setBindName(e.target.value)}
          />
          <select
            className="input"
            value={bindTarget}
            onChange={(e) => setBindTarget(e.target.value)}
            aria-label="対象ファイル"
          >
            <option value="">対象ファイルを選択</option>
            {files.map((f) => (
              <option key={f.identifier} value={f.identifier} title={`${f.originalName} (${f.identifier})`}>
                {`${f.originalName} (${truncateHash(f.identifier)})`}
              </option>
            ))}
          </select>
          <button className="button" disabled={busy || !selected || !bindName.trim() || !bindTarget} onClick={() => void bind()}>
            バインド
          </button>
        </div>
        <h3>直接アップロード</h3>
        <div className="row">
          <input
            className="input"
            placeholder="ファイル名（省略時は元の名前）"
            value={namedName}
            onChange={(e) => setNamedName(e.target.value)}
          />
          <button className="button secondary" disabled={busy || !selected} onClick={() => namedFileInput.current?.click()}>
            ファイルを選択してアップロード
          </button>
        </div>
        <input
          ref={namedFileInput}
          type="file"
          multiple
          hidden
          onChange={(e) => {
            if (e.target.files) void uploadNamed(e.target.files);
            e.target.value = "";
          }}
        />
        {bulkBar("named", selNamed.size, namedFiles.filter((f) => selNamed.has(f.name)).map((f) => f.url))}
        {namedFiles.length === 0 ? (
          <p>名前指定ファイルがありません。</p>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>
                    <input
                      type="checkbox"
                      aria-label="すべて選択"
                      checked={namedFiles.length > 0 && selNamed.size === namedFiles.length}
                      onChange={() => toggleAll(setSelNamed, namedFiles.map((f) => f.name), selNamed)}
                    />
                  </th>
                  <th>ファイル名</th>
                  <th>バインド先</th>
                  <th>配信URL</th>
                  <th>サイズ</th>
                  <th>更新日時</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {namedFiles.map((f) => (
                  <tr key={f.name}>
                    <td>
                      <input
                        type="checkbox"
                        aria-label={`${f.name} を選択`}
                        checked={selNamed.has(f.name)}
                        onChange={() => toggle(setSelNamed, f.name)}
                      />
                    </td>
                    <td>{f.name}</td>
                    <td title={f.boundIdentifier || undefined}>
                      {f.boundIdentifier
                        ? `${f.boundOriginalName || f.originalName} (${truncateHash(f.boundIdentifier)})`
                        : "直接アップロード"}
                    </td>
                    <td>
                      <a href={f.url} target="_blank" rel="noopener noreferrer">
                        {f.url}
                      </a>
                    </td>
                    <td>{formatSize(f.size)}</td>
                    <td>{new Date(f.updatedAt).toLocaleString("ja-JP")}</td>
                    <td>
                      <div className="row nowrap">
                        <button className="button secondary" onClick={() => navigator.clipboard.writeText(f.url)}>
                          URLをコピー
                        </button>
                        <button className="button secondary" onClick={() => void purge(f.url)}>
                          パージ
                        </button>
                        <button className="button danger" onClick={() => void removeNamed(f)}>
                          削除
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

       )}
      {view === "root" && (
      <section className="panel" aria-labelledby="root-title">
        <h2 id="root-title">ルートファイル</h2>
        <p>
          全サービス共通のファイルを、ファイル名そのままで
          cdn.tsunasora.com/&lt;ファイル名&gt; から配信します（logo.png、favicon.icoなど）。
          同名でアップロードすると上書きされます。
        </p>
        <div className="row">
          <input
            className="input"
            placeholder="ファイル名（省略時は元の名前）"
            value={rootName}
            onChange={(e) => setRootName(e.target.value)}
          />
        </div>
        <div
          className={`drop${rootDragging ? " dragging" : ""}`}
          onDragOver={(e) => {
            e.preventDefault();
            setRootDragging(true);
          }}
          onDragLeave={() => setRootDragging(false)}
          onDrop={(e) => {
            e.preventDefault();
            setRootDragging(false);
            void uploadRoot(e.dataTransfer.files);
          }}
          onClick={() => rootFileInput.current?.click()}
        >
          ここにファイルをドロップ、またはクリックして選択（1ファイル100MBまで）
        </div>
        <input
          ref={rootFileInput}
          type="file"
          multiple
          hidden
          onChange={(e) => {
            if (e.target.files) void uploadRoot(e.target.files);
            e.target.value = "";
          }}
        />
        {bulkBar("root", selRoot.size, rootFiles.filter((f) => selRoot.has(f.name)).map((f) => f.url))}
        {rootFiles.length === 0 ? (
          <p>ルートファイルがありません。</p>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>
                    <input
                      type="checkbox"
                      aria-label="すべて選択"
                      checked={rootFiles.length > 0 && selRoot.size === rootFiles.length}
                      onChange={() => toggleAll(setSelRoot, rootFiles.map((f) => f.name), selRoot)}
                    />
                  </th>
                  <th>ファイル名</th>
                  <th>配信URL</th>
                  <th>サイズ</th>
                  <th>更新日時</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {rootFiles.map((f) => (
                  <tr key={f.name}>
                    <td>
                      <input
                        type="checkbox"
                        aria-label={`${f.name} を選択`}
                        checked={selRoot.has(f.name)}
                        onChange={() => toggle(setSelRoot, f.name)}
                      />
                    </td>
                    <td>{f.name}</td>
                    <td>
                      <a href={f.url} target="_blank" rel="noopener noreferrer">
                        {f.url}
                      </a>
                    </td>
                    <td>{formatSize(f.size)}</td>
                    <td>{new Date(f.updatedAt).toLocaleString("ja-JP")}</td>
                    <td>
                      <div className="row nowrap">
                        <button className="button secondary" onClick={() => navigator.clipboard.writeText(f.url)}>
                          URLをコピー
                        </button>
                        <button className="button secondary" onClick={() => void purge(f.url)}>
                          パージ
                        </button>
                        <button className="button danger" onClick={() => void removeRoot(f)}>
                          削除
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      )}
      {view === "pending" && (
      <section className="panel" aria-labelledby="pending-title">
        <h2 id="pending-title">パージ未確認</h2>
        <p>
          削除済みですが、Cloudflareキャッシュのパージを確認できていないファイルです。
          パージを再試行して確認できればリストから消えます。確認できないまま消す場合は完全削除してください。
        </p>
        {!purgeConfigured && (
          <p className="error" role="alert">
            Cloudflare APIトークンが未設定のため、パージを確認できません。登録されるまでこのリストに残ります。
          </p>
        )}
        {selPending.size > 0 && (
          <div className="row bulk-bar" role="toolbar" aria-label="一括操作">
            <span>{selPending.size}件選択中</span>
            <button
              className="button secondary"
              disabled={busy}
              onClick={() => void retryPending(pending.filter((it) => selPending.has(it.url)).map((it) => it.url))}
            >
              一括パージ再試行
            </button>
            <button
              className="button danger"
              disabled={busy}
              onClick={() => void forceDeletePending(pending.filter((it) => selPending.has(it.url)).map((it) => it.url))}
            >
              一括完全削除
            </button>
          </div>
        )}
        {pending.length === 0 ? (
          <p>パージ未確認のファイルはありません。</p>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>
                    <input
                      type="checkbox"
                      aria-label="すべて選択"
                      checked={pending.length > 0 && selPending.size === pending.length}
                      onChange={() => toggleAll(setSelPending, pending.map((it) => it.url), selPending)}
                    />
                  </th>
                  <th>ファイル</th>
                  <th>配信URL</th>
                  <th>削除日時</th>
                  <th>状態</th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                {pending.map((it) => (
                  <tr key={it.url}>
                    <td>
                      <input
                        type="checkbox"
                        aria-label={`${it.name} を選択`}
                        checked={selPending.has(it.url)}
                        onChange={() => toggle(setSelPending, it.url)}
                      />
                    </td>
                    <td>{it.service ? `${it.service}/` : ""}{it.name}</td>
                    <td>{it.url}</td>
                    <td>{new Date(it.deletedAt).toLocaleString("ja-JP")}</td>
                    <td>パージ未確認{it.lastError ? `（${it.lastError}）` : ""}</td>
                    <td>
                      <div className="row nowrap">
                        <button className="button secondary" disabled={busy} onClick={() => void retryPending([it.url])}>
                          パージ再試行
                        </button>
                        <button className="button danger" disabled={busy} onClick={() => void forceDeletePending([it.url])}>
                          完全削除
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
      )}
      <footer>© 2026 つなそらグループ</footer>
      </main>
    </div>
  );
}
