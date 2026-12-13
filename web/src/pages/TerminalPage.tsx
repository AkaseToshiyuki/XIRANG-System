import type { JobSeed } from "../lib/jobScript";
import { pollWhileVisible } from "../lib/telemetry-polling";
import { FileBrowser } from "../components/FileBrowser";
import { TerminalFiles } from "../lib/terminal-files";
import { effectiveNodeRoles, nodeDisplayName } from "../lib/node-name";
import { FormEvent, useEffect, useMemo, useRef, useState } from "react";
import type { Terminal } from "@xterm/xterm";
import type { SearchAddon } from "@xterm/addon-search";
import "@xterm/xterm/css/xterm.css";
import { createTerminalTicket, getNodes } from "../api/client";
import type { ClusterNode, Job } from "../api/contracts";
import { InteractiveTerminalControls } from "../components/InteractiveTerminalControls";
import { usePreferences } from "../app/preferences";
import { createTerminalDisplay, readTerminalFontSize, saveTerminalFontSize, terminalFontSizes, terminalSearchDecorations } from "../lib/terminal-display";

type Credentials = { username: string; password: string };
type Status = "closed" | "connecting" | "open";

function computeTerminalAvailable(node: ClusterNode, now: number): boolean {
  // The scheduler treats nodes enrolled before roles were recorded as compute nodes.
  const compute = effectiveNodeRoles(node).includes("compute");
  return compute && node.status === "ready" && (!node.desiredStatus || node.desiredStatus === "ready")
    && !node.certificateRevokedAt && node.capabilities?.includes("managed-interactive-v1") === true
    && now - Date.parse(node.lastSeenAt) <= 120_000;
}

export function TerminalPage({ token, isAdmin = false, onCreateJob }: { token: string; isAdmin?: boolean; onCreateJob?: (seed: JobSeed) => void }) {
  const { t, terminalPolling: polling } = usePreferences();
  const translate = useRef(t);
  translate.current = t;
  const [nodes, setNodes] = useState<ClusterNode[]>([]);
  const [preferredID, setPreferredID] = useState("");
  const [mode, setMode] = useState<"compute" | "admin">("compute");
  const [workload, setWorkload] = useState<Job | null>(null);
  const [status, setStatus] = useState<Status>("closed");
  const targets = useMemo(() => {
    const now = Date.now();
    const availableForSSH = (node: ClusterNode) => ["ready", "cordoned", "draining"].includes(node.status);
    const visible = nodes.filter((node) => !node.removedAt && node.status !== "removed" && (mode === "compute" || availableForSSH(node)));
    const options = visible.map((node) => ({ node, available: mode === "admin" || computeTerminalAvailable(node, now) }));
    return options.sort((a, b) => Number(b.available) - Number(a.available)
      || (b.node.computePriority ?? 0) - (a.node.computePriority ?? 0));
  }, [nodes, mode]);
  const preferred = targets.find(({ node }) => node.id === preferredID);
  // Cordoning prevents new allocations. Keep an already attached workload on its original node.
  const keepAttached = status === "open" && workload?.nodeId === preferredID
    && (preferred?.node.status === "cordoned" || preferred?.node.status === "draining" || preferred?.node.desiredStatus === "cordoned");
  const target = preferred?.available || keepAttached ? preferred : targets.find((option) => option.available);
  const nodeID = target?.node.id ?? "";
  useEffect(() => { setPreferredID(nodeID); }, [nodeID]);
  const canConnect = mode === "admin" || Boolean(workload && workload.nodeId === nodeID && workload.status !== "canceling");
  const [login, setLogin] = useState(false);
  const [error, setError] = useState("");
  const [fontSize, setFontSize] = useState(readTerminalFontSize);
  const [expanded, setExpanded] = useState(false);
  const [dimensions, setDimensions] = useState({ cols: 0, rows: 0 });
  const [searchOpen, setSearchOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [matches, setMatches] = useState({ resultIndex: -1, resultCount: 0 });
  const searchInput = useRef<HTMLInputElement>(null);
  const container = useRef<HTMLElement>(null);
  const search = useRef<SearchAddon | null>(null);
  const fitSize = useRef<(() => void) | null>(null);
  const host = useRef<HTMLDivElement>(null);
  const terminal = useRef<Terminal | null>(null);
  const files = useRef<TerminalFiles | null>(null);
  const [filesOpen, setFilesOpen] = useState(false);
  const [transferActive, setTransferActive] = useState(false);
  const canBrowse = mode === "compute" && status === "open" && target?.node.capabilities?.includes("managed-interactive-files-v1");
  const socket = useRef<WebSocket | null>(null);
  const request = useRef<AbortController | null>(null);
  const credentials = useRef<Credentials | null>(null);
  const generation = useRef(0);
  const ready = useRef(false);
  const selectedNode = useRef(nodeID);
  selectedNode.current = canConnect ? nodeID : "";

  function disconnect() {
    files.current?.close(); files.current = null; setFilesOpen(false); setTransferActive(false);
    generation.current++;
    ready.current = false;
    request.current?.abort();
    request.current = null;
    if (credentials.current) credentials.current.password = "";
    credentials.current = null;
    const old = socket.current;
    socket.current = null;
    old?.close();
  }

  useEffect(() => {
    async function refreshNodes(signal: AbortSignal) {
      try {
        const items = await getNodes(token, signal);
        if (signal.aborted) return;
        setNodes(items);
        setError((current) => current === "nodes_unavailable" ? "" : current);
      } catch {
        if (!signal.aborted) setError("nodes_unavailable");
        return false;
      }
    }
    return pollWhileVisible(refreshNodes, polling);
  }, [token, polling]);

  useEffect(() => {
    const display = createTerminalDisplay(host.current!, readTerminalFontSize(), () => {
      const t = translate.current;
      return t("按住 Ctrl 或 ⌘ 点击打开链接", "Ctrl or ⌘ + click to open link");
    });
    const { term } = display;
    terminal.current = term;
    search.current = display.search;
    fitSize.current = display.fitSize;
    setDimensions({ cols: term.cols, rows: term.rows });
    const results = display.search.onDidChangeResults(setMatches);
    term.attachCustomKeyEventHandler((event) => {
      if (event.type === "keydown" && (event.ctrlKey || event.metaKey) && event.shiftKey && event.key.toLowerCase() === "f") {
        event.preventDefault(); setSearchOpen(true); return false;
      }
      if (event.type === "keydown" && event.key === "Enter" && !ready.current && selectedNode.current) { setLogin(true); return false; }
      return true;
    });
    const send = (data: Uint8Array) => {
      const current = socket.current;
      if (!ready.current || current?.readyState !== WebSocket.OPEN) return;
      if (current.bufferedAmount + data.length > 1024 * 1024) { current.close(); return; }
      for (let offset = 0; offset < data.length; offset += 16384) current.send(data.slice(offset, offset + 16384));
    };
    const input = term.onData((data) => send(new TextEncoder().encode(data)));
    const binary = term.onBinary((data) => send(Uint8Array.from(data, (character) => character.charCodeAt(0))));
    const resize = term.onResize(({ cols, rows }) => {
      setDimensions({ cols, rows });
      if (ready.current && socket.current?.readyState === WebSocket.OPEN) socket.current.send(JSON.stringify({ type: "resize", columns: cols, rows }));
    });
    return () => {
      disconnect();
      results.dispose(); input.dispose(); binary.dispose(); resize.dispose(); display.dispose();
      terminal.current = null; search.current = null; fitSize.current = null;
    };
  }, [token]);

  useEffect(() => {
    disconnect();
    terminal.current?.reset();
    setSearchOpen(false); setQuery("");
    setStatus("closed");
    setError("");
    setLogin(Boolean(nodeID) && canConnect);
    return disconnect;
  }, [nodeID, token, mode, workload?.id, canConnect]);

  useEffect(() => {
    if (terminal.current) terminal.current.options.fontSize = fontSize;
    saveTerminalFontSize(fontSize);
    fitSize.current?.();
  }, [fontSize]);

  useEffect(() => {
    if (searchOpen) searchInput.current?.focus();
    else search.current?.clearDecorations();
    fitSize.current?.();
  }, [searchOpen]);

  useEffect(() => {
    if (!searchOpen || !query) { search.current?.clearDecorations(); setMatches({ resultIndex: -1, resultCount: 0 }); return; }
    search.current?.findNext(query, { incremental: true, decorations: terminalSearchDecorations });
  }, [query, searchOpen]);

  useEffect(() => {
    if (!expanded || !container.current) return;
    const previous = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    const siblings: Array<[HTMLElement, boolean]> = [];
    let current: HTMLElement | null = container.current;
    while (current?.parentElement) {
      for (const sibling of current.parentElement.children) {
        if (sibling instanceof HTMLElement && sibling !== current) { siblings.push([sibling, sibling.inert]); sibling.inert = true; }
      }
      current = current.parentElement;
      if (current === document.body) break;
    }
    return () => {
      document.body.style.overflow = previous;
      for (const [sibling, inert] of siblings) sibling.inert = inert;
    };
  }, [expanded]);

  useEffect(() => { terminal.current?.textarea?.setAttribute("aria-label", t("终端输入", "Terminal input")); }, [t, token]);

  useEffect(() => {
    if (host.current) host.current.inert = login;
    // Only the terminal is blocked by its login panel. Do not steal focus from
    // navigation, settings or the node selector when a connection completes.
    const active = document.activeElement;
    if (!login && nodeID && (active === document.body || host.current?.parentElement?.contains(active))) terminal.current?.focus();
  }, [login, status, nodeID]);

  async function connect(value: Credentials) {
    disconnect();
    const currentGeneration = generation.current;
    const controller = new AbortController();
    request.current = controller;
    credentials.current = value;
    setStatus("connecting");
    setError("");
    try {
      if (mode === "compute" && !workload) throw new Error("allocation_unavailable");
      const ticket = await createTerminalTicket(nodeID, token, controller.signal, mode === "compute" ? workload?.id : undefined);
      if (generation.current !== currentGeneration) return;
      const scheme = window.location.protocol === "https:" ? "wss" : "ws";
      const next = new WebSocket(`${scheme}://${window.location.host}/api/v1/terminal/connect?ticket=${encodeURIComponent(ticket)}`);
      socket.current = next;
      const browser = new TerminalFiles(next);
      files.current = browser;
      next.binaryType = "arraybuffer";
      let closeCode = "connection_lost";
      let pendingOutput = 0;
      const current = () => generation.current === currentGeneration && socket.current === next;
      const timeout = window.setTimeout(() => {
        if (current() && !ready.current) { closeCode = "connection_timeout"; next.close(); }
      }, 40000);
      next.onopen = () => {
        if (!current()) { value.password = ""; next.close(); return; }
        next.send(JSON.stringify({ type: "auth", ...(mode === "compute" ? { accountPassword: value.password } : value), columns: terminal.current?.cols ?? 120, rows: terminal.current?.rows ?? 36 }));
        value.password = "";
        credentials.current = null;
      };
      next.onmessage = (event) => {
        if (!current()) return;
        if (typeof event.data !== "string") {
          const bytes = new Uint8Array(event.data);
          pendingOutput += bytes.length;
          if (pendingOutput > 1024 * 1024) { closeCode = "output_overflow"; next.close(); return; }
          terminal.current?.write(bytes, () => { pendingOutput -= bytes.length; });
          return;
        }
        try {
          const message = JSON.parse(event.data);
          if (message.type === "files") { browser.reply(message); return; }
          if (message.type === "ready") {
            browser.configure(message.fileLanes, message.fileWindow);
            window.clearTimeout(timeout);
            ready.current = true;
            setStatus("open"); setLogin(false); setError("");
            next.send(JSON.stringify({ type: "resize", columns: terminal.current?.cols ?? 120, rows: terminal.current?.rows ?? 36 }));
          } else if (message.type === "error" || message.type === "closed") {
            closeCode = message.code;
            ready.current = false;
            setError(message.code); setStatus("closed"); setLogin(true);
          }
        } catch { closeCode = "connection_lost"; next.close(); }
      };
      next.onclose = () => {
        browser.close();
        window.clearTimeout(timeout);
        value.password = "";
        if (!current()) return;
        files.current = null; setFilesOpen(false); setTransferActive(false);
        credentials.current = null;
        socket.current = null; ready.current = false;
        setStatus("closed"); setError(closeCode); setLogin(true);
        const t = translate.current;
        terminal.current?.writeln(t("\r\n连接已断开。", "\r\nDisconnected."));
      };
      next.onerror = () => { closeCode = "connection_lost"; };
    } catch {
      value.password = "";
      if (generation.current !== currentGeneration) return;
      credentials.current = null;
      setStatus("closed"); setError("connection_failed");
    }
  }

  const message = terminalMessage(error, t, mode === "compute");
  function findMatch(previous = false) {
    if (!query) return;
    const options = { decorations: terminalSearchDecorations };
    if (previous) search.current?.findPrevious(query, options);
    else search.current?.findNext(query, options);
  }
  function closeSearch() { setSearchOpen(false); terminal.current?.focus(); }
  return <section ref={container} className={`terminal-page${expanded ? " terminal-page--expanded" : ""}`} role={expanded ? "dialog" : undefined} aria-modal={expanded || undefined} aria-label={expanded ? t("终端连接", "Terminal access") : undefined}>
    <h1 className="sr-only">{t("终端连接", "Terminal access")}</h1>
    <div className="terminal-toolbar">
      {isAdmin && <label><span>{t("终端类型", "Terminal type")}</span><select aria-label={t("终端类型", "Terminal type")} value={mode} onChange={(event) => setMode(event.target.value as "compute" | "admin")}><option value="compute">{t("计算终端", "Compute terminal")}</option><option value="admin">{t("管理员 SSH", "Administrator SSH")}</option></select></label>}
      <label className="terminal-target"><span>{t("目标节点", "Target node")}</span><select aria-label={t("目标节点", "Target node")} value={nodeID} disabled={!targets.length} onChange={(event) => setPreferredID(event.target.value)}>
        {!nodeID && <option value="" disabled>{t("暂无可连接节点", "No available nodes")}</option>}
        {targets.map(({ node, available }) => <option value={node.id} key={node.id} disabled={!available}>{nodeDisplayName(node)} · {node.architecture}</option>)}
      </select></label>
      <div className="terminal-actions">
        {status !== "closed" && <button type="button" className="secondary-button" onClick={() => { disconnect(); setStatus("closed"); setLogin(false); }}>{t("断开连接", "Detach")}</button>}
        <label><span>{t("字号", "Font size")}</span><select aria-label={t("终端字号", "Terminal font size")} value={fontSize} onChange={(event) => setFontSize(Number(event.target.value))}>{terminalFontSizes.map((size) => <option value={size} key={size}>{size} px</option>)}</select></label>
        <button type="button" className="secondary-button" aria-expanded={searchOpen} aria-controls="terminal-search" disabled={login} title="Ctrl+Shift+F / ⌘+Shift+F" onClick={() => setSearchOpen((value) => !value)}>{t("搜索", "Search")}</button>
        {canBrowse && <button type="button" className="secondary-button" aria-expanded={filesOpen} aria-controls="terminal-files" onClick={() => setFilesOpen(v => !v)}>{t("文件管理", "Files")}</button>}
        <button type="button" className="secondary-button" aria-pressed={expanded} onClick={() => setExpanded((value) => !value)}>{expanded ? t("还原窗口", "Restore terminal") : t("展开终端", "Expand terminal")}</button>
      </div>
    </div>
    {mode === "compute" && target && <InteractiveTerminalControls key={nodeID} token={token} node={target.node} onSelection={setWorkload} onCreateJob={transferActive ? undefined : onCreateJob} />}
    {searchOpen && <div className="terminal-search" id="terminal-search" role="search" aria-label={t("搜索终端输出", "Search terminal output")} onKeyDown={(event) => {
      if (event.key === "Escape") { event.preventDefault(); closeSearch(); }
      if (event.key === "Enter") { event.preventDefault(); findMatch(event.shiftKey); }
    }}>
      <input ref={searchInput} aria-label={t("搜索终端输出", "Search terminal output")} value={query} maxLength={256} onChange={(event) => setQuery(event.target.value)} />
      <span role="status">{query ? (matches.resultCount > 0 ? `${Math.max(0, matches.resultIndex + 1)} / ${matches.resultCount}` : t("无匹配", "No matches")) : ""}</span>
      <button type="button" className="secondary-button" disabled={!query} aria-label={t("上一个匹配", "Previous match")} onClick={() => findMatch(true)}>↑</button>
      <button type="button" className="secondary-button" disabled={!query} aria-label={t("下一个匹配", "Next match")} onClick={() => findMatch()}>↓</button>
      <button type="button" className="secondary-button" aria-label={t("关闭搜索", "Close search")} onClick={closeSearch}>×</button>
    </div>}
    <div className="terminal-status"><span data-status={status}>{status === "open" ? t("已连接", "Connected") : status === "connecting" ? t("连接中…", "Connecting…") : t("未连接", "Disconnected")}</span><span aria-label={t("终端尺寸", "Terminal dimensions")}>{dimensions.cols} × {dimensions.rows}</span></div>
    <div className="terminal-screen" data-status={status} aria-label={t("SSH 终端", "SSH terminal")}>
      <div ref={host} className="terminal-emulator" aria-hidden={login || undefined} onClick={() => { if (status === "closed" && nodeID && canConnect) setLogin(true); }} />
      {canBrowse && (filesOpen || transferActive) && files.current && <aside hidden={!filesOpen} id="terminal-files" className="terminal-files" aria-label={t("终端文件", "Terminal files")}>
        <FileBrowser access={files.current} compact onTransferActive={setTransferActive} title={t("主目录", "Home directory")} onClose={() => { setFilesOpen(false); terminal.current?.focus(); }} />
      </aside>}
      {!nodeID && <p className="terminal-empty" role="status">{message || t("暂无可连接节点", "No available nodes")}</p>}
      {login && canConnect && <SSHLogin compute={mode === "compute"} key={`${nodeID}:${mode}:${workload?.id ?? ""}`} nodeName={target ? nodeDisplayName(target.node) : nodeID} busy={status === "connecting"} error={message} onSubmit={(value) => void connect(value)} onClose={() => { disconnect(); setStatus("closed"); setLogin(false); }} />}
    </div>
  </section>;
}

function SSHLogin({ nodeName, compute, busy, error, onSubmit, onClose }: { nodeName: string; compute: boolean; busy: boolean; error: string; onSubmit: (value: Credentials) => void; onClose: () => void }) {
  const { t } = usePreferences();
  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (busy) return;
    const form = event.currentTarget;
    const data = new FormData(form);
    const value = { username: String(data.get("username") ?? "").trim(), password: String(data.get("password") ?? "") };
    const password = form.elements.namedItem("password");
    if (password instanceof HTMLInputElement) password.value = "";
    onSubmit(value);
  }
  return <div className="ssh-login-overlay">
    <div className="ssh-login" role="dialog" aria-modal="false" aria-labelledby="ssh-login-title" onKeyDown={(event) => { if (event.key === "Escape") { event.preventDefault(); event.stopPropagation(); onClose(); } }}>
      <form onSubmit={submit} autoComplete="off">
        <h2 id="ssh-login-title">{compute ? t("连接计算终端", "Connect to compute terminal") : t("SSH 登录", "SSH sign in")}</h2>
        <p>{nodeName}</p>
        {!compute && <label><span>{t("用户名", "Username")}</span><input name="username" autoComplete="off" maxLength={256} required autoFocus disabled={busy} /></label>}
        <label><span>{compute ? t("XIRANG 账户密码", "XIRANG account password") : t("密码", "Password")}</span><input name="password" type="password" autoComplete="off" maxLength={4096} required autoFocus={compute} disabled={busy} /></label>
        {error && <p className="error-banner" role="alert">{error}</p>}
        <footer><button type="button" className="secondary-button" onClick={onClose}>{t("取消", "Cancel")}</button><button className="primary-button" disabled={busy}>{busy ? t("连接中…", "Connecting…") : t("登录", "Sign in")}</button></footer>
      </form>
    </div>
  </div>;
}

function terminalMessage(code: string, t: (zh: string, en: string) => string, compute: boolean): string {
  switch (code) {
    case "": return "";
    case "allocation_unavailable": return t("计算任务暂时无法连接，请检查任务和节点状态。", "The compute workload cannot be attached. Check the workload and node status.");
    case "account_authentication_failed": return t("XIRANG 账户验证失败，请检查账户密码后重试。", "XIRANG sign-in failed. Check your account password and try again.");
    case "authentication_failed": return compute ? t("节点计算账户连接失败。", "Could not connect to the node compute account.") : t("SSH 登录失败，请检查用户名和密码以及节点的密码登录设置。", "SSH sign-in failed. Check your username, password and the node's password login settings.");
    case "host_key_rejected": case "host_key_unavailable": return t("无法验证节点的 SSH 主机密钥，请联系管理员检查主控节点的 known_hosts。", "Cannot verify the node's SSH host key. Ask an administrator to check the controller's known_hosts.");
    case "node_unavailable": case "nodes_unavailable": return t("节点不可用，请重新选择节点。", "Node unavailable. Select another node.");
    case "network_unavailable": return t("主控节点无法连接目标节点的 SSH 服务。", "The controller cannot reach the node's SSH service.");
    case "invalid_credentials": return compute ? t("请输入 XIRANG 账户密码。", "Enter your XIRANG account password.") : t("请输入有效的 SSH 用户名和密码。", "Enter a valid SSH username and password.");
    case "shell_unavailable": return t("该账户无法打开交互终端，请检查节点的 SSH 配置。", "This account cannot open an interactive shell. Check the node's SSH configuration.");
    case "idle_timeout": return t("连接因闲置超时断开，请重新登录。", "The idle connection expired. Sign in again.");
    case "session_timeout": return t("连接已到期，请重新登录。", "The session expired. Sign in again.");
    case "session_closed": return t("会话已结束。", "Session ended.");
    default: return t("连接已断开或未能建立，请重新登录。", "The connection closed or could not be established. Sign in again.");
  }
}
