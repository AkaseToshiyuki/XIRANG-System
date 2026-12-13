import { pollWhileVisible } from "../lib/telemetry-polling";
import { refreshModes } from "./preferences";
import { FormEvent, lazy, ReactNode, Suspense, useEffect, useState } from "react";
import { exchangeAPIToken, getClusterBranding, getPrincipal, getSetupStatus, getTelemetryInterval, getVersion, loginLocalUser, registerLocalUser, setupAdmin, updateTelemetryInterval } from "../api/client";
import type { JobSeed } from "../lib/jobScript";
import type { ClusterBranding, AccessPrincipal, VersionInfo } from "../api/contracts";
import { PageErrorBoundary } from "../components/PageErrorBoundary";
import { WorkspaceIcon } from "../components/WorkspaceIcon";
import { usePreferences } from "./preferences";

import { EmailChallengeForm } from "../components/AccountEmail";
import { defaultClusterBranding, defaultClusterLogo } from "./branding";

const OverviewPage = lazy(() => import("../pages/OverviewPage").then(module => ({ default: module.OverviewPage })));
const AlertsPage = lazy(() => import("../pages/AlertsPage").then(module => ({ default: module.AlertsPage })));
const NodesPage = lazy(() => import("../pages/NodesPage").then(module => ({ default: module.NodesPage })));
const TopologyPage = lazy(() => import("../pages/TopologyPage").then(module => ({ default: module.TopologyPage })));
const EnrollmentPage = lazy(() => import("../pages/EnrollmentPage").then(module => ({ default: module.EnrollmentPage })));
const SoftwarePage = lazy(() => import("../pages/SoftwarePage").then(module => ({ default: module.SoftwarePage })));
const AccessPage = lazy(() => import("../pages/AccessPage").then(module => ({ default: module.AccessPage })));
const StoragePage = lazy(() => import("../pages/StoragePage").then(module => ({ default: module.StoragePage })));
const TerminalPage = lazy(() => import("../pages/TerminalPage").then(module => ({ default: module.TerminalPage })));
const AccountingPage = lazy(() => import("../pages/AccountingPage").then(module => ({ default: module.AccountingPage })));
const HealthPage = lazy(() => import("../pages/HealthPage").then(module => ({ default: module.HealthPage })));
const ProfilePage = lazy(() => import("../pages/ProfilePage"));
const SettingsPage = lazy(() => import("../pages/SettingsPage").then(module => ({ default: module.SettingsPage })));
const JobsPage = lazy(() => import("../pages/JobsPage").then(module => ({ default: module.JobsPage })));
const QueuesPage = lazy(() => import("../pages/QueuesPage").then(module => ({ default: module.QueuesPage })));
const advancedJobsPath = "/jobs/advanced";

const navigation = [
  { label: "Overview", en: "Cluster overview", zh: "集群概览", icon: "overview", path: "/", available: true },
  { label: "Topology", en: "Network topology", zh: "网络拓扑", icon: "topology", path: "/topology", available: true },
  { label: "Alerts", en: "Alert center", zh: "告警中心", icon: "alerts", path: "/alerts", available: true },
  { label: "Health", en: "System health", zh: "系统健康", icon: "health", path: "/health", available: true },
  { label: "Nodes", en: "Node status", zh: "节点状态", icon: "nodes", path: "/nodes", available: true },
  { label: "Enrollment", en: "Node enrollment", zh: "节点接入", icon: "enrollment", path: "/enrollment", available: true },
  { label: "Jobs", en: "Job scheduling", zh: "作业调度", icon: "jobs", path: "/jobs", available: true },
  { label: "Builds", en: "Software library", zh: "软件库", icon: "builds", path: "/builds", available: true },
  { label: "Storage", en: "Shared storage", zh: "共享存储", icon: "storage", path: "/storage", available: true },
  { label: "Accounting", en: "Usage accounting", zh: "用量核算", icon: "accounting", path: "/accounting", available: true },
  { label: "Terminal", en: "Terminal access", zh: "终端连接", icon: "terminal", path: "/terminal", available: true },
  { label: "Profile", en: "My profile", zh: "个人信息", icon: "profile", path: "/profile", available: true },
  { label: "Settings", en: "Cluster settings", zh: "集群设置", icon: "settings", path: "/settings", available: true },
  { label: "Access", en: "Identity management", zh: "身份管理", icon: "access", path: "/access", available: true },
] as const;

type Page = typeof navigation[number]["label"] | "JobSettings";

export function App() {
  const { language, refreshSeconds, setRefreshSeconds, refreshMode, setRefreshMode, t } = usePreferences();
  const [active, setActive] = useState<Page>(() => pageFromPath(window.location.pathname) ?? "Overview");
  const [branding, setBranding] = useState<ClusterBranding>(defaultClusterBranding);
  const [version, setVersion] = useState<VersionInfo | null>(null);
  const [principal, setPrincipal] = useState<AccessPrincipal | null>(null);
  const [token, setToken] = useState("");
  const [jobSeed, setJobSeed] = useState<JobSeed>();
  useEffect(() => { if (active !== "Jobs" || !token) setJobSeed(undefined); }, [active, token]);
  const [tokenInput, setTokenInput] = useState("");
  const [authError, setAuthError] = useState("");
  const [authenticating, setAuthenticating] = useState(false);
  const [setupToken, setSetupToken] = useState("");
  const [setupRequired, setSetupRequired] = useState(false);
  const [authMode, setAuthMode] = useState<"login" | "register" | "token" | "verify" | "forgot">("login");
  const [credentials, setCredentials] = useState({ username: "", displayName: "", email: "", password: "" });
  const [authNotice, setAuthNotice] = useState("");
  const [refreshDraft, setRefreshDraft] = useState(() => String(refreshSeconds));
  const [refreshSaving, setRefreshSaving] = useState(false);
  const [refreshError, setRefreshError] = useState("");

  useEffect(() => {
    const refresh = (signal: AbortSignal) => getClusterBranding(signal).then((value) => {
      if (!signal.aborted) setBranding((current) => value.revision >= current.revision ? value : current);
    }).catch(() => undefined);
    return pollWhileVisible(refresh, 60_000);
  }, []);

  useEffect(() => { document.title = branding.name === "XIRANG" ? "XIRANG System" : branding.name; }, [branding.name]);

  useEffect(() => setRefreshDraft(String(refreshSeconds)), [refreshSeconds]);

  useEffect(() => {
    const controller = new AbortController();
    getVersion(controller.signal).then(setVersion).catch(() => setVersion(null));
    getSetupStatus().then((required) => { setSetupRequired(required); if (required) setAuthMode("register"); }).catch(() => undefined);
    return () => controller.abort();
  }, []);

  useEffect(() => {
    if (!token) return;
    const controller = new AbortController();
    getTelemetryInterval(token, controller.signal).then((settings) => {
      setRefreshSeconds(settings.intervalSeconds);
      setRefreshError("");
    }).catch((cause) => {
      if (!controller.signal.aborted) setRefreshError(cause instanceof Error ? cause.message : "Unable to read telemetry interval");
    });
    return () => controller.abort();
  }, [token]);

  useEffect(() => {
    const synchronizePath = () => {
      const path = normalizedPath(window.location.pathname);
      const page = pageFromPath(path);
      if (page === "Profile" && path !== "/profile") {
        window.history.replaceState(window.history.state, "", "/profile" + window.location.hash);
      } else if (isLegacyHardwarePath(path)) {
        window.history.replaceState(window.history.state, "", "/settings?section=maintenance#node-hardware");
      } else if (path === "/queues") {
        window.history.replaceState(window.history.state, "", advancedJobsPath + window.location.search + window.location.hash);
      } else if (!page) window.history.replaceState({}, "", "/");
      setActive(page ?? "Overview");
    };
    synchronizePath();
    window.addEventListener("popstate", synchronizePath);
    return () => window.removeEventListener("popstate", synchronizePath);
  }, []);

  useEffect(() => {
    if (!principal || pagePermitted(active, principal)) return;
    const fallback = active === "Settings" && principal.userId ? "Profile" : active === "Jobs" && pagePermitted("JobSettings", principal) ? "JobSettings" : "Overview";
    if (active === fallback) return;
    window.history.replaceState({}, "", pagePath(fallback));
    setActive(fallback);
  }, [active, principal]);

  function navigate(page: Page) {
    const path = pagePath(page);
    if (normalizedPath(window.location.pathname) !== path) window.history.pushState({}, "", path);
    setActive(page);
  }

  async function commitRefreshDraft() {
    const parsed = Number(refreshDraft);
    const bounded = Math.min(60, Math.max(2, Math.round(Number.isFinite(parsed) ? parsed : refreshSeconds)));
    if (principal?.role !== "admin" || !token) {
      setRefreshDraft(String(refreshSeconds));
      return;
    }
    setRefreshSaving(true);
    try {
      const settings = await updateTelemetryInterval(bounded, token);
      setRefreshSeconds(settings.intervalSeconds);
      setRefreshError("");
    } catch (cause) {
      setRefreshDraft(String(refreshSeconds));
      setRefreshError(cause instanceof Error ? cause.message : "Unable to update telemetry interval");
    } finally {
      setRefreshSaving(false);
    }
  }

  async function authenticate(event: FormEvent) {
    event.preventDefault();
    setAuthenticating(true);
    setAuthError("");
    try {
      const credential = tokenInput.trim();
      const session = credential.startsWith("xat.") ? await exchangeAPIToken(credential) : credential;
      const authenticatedPrincipal = await getPrincipal(session);
      setToken(session);
      setPrincipal(authenticatedPrincipal);
      setTokenInput("");
      setAuthMode("login");
    } catch (cause) {
      setAuthError(cause instanceof Error ? cause.message : "Authentication failed");
    } finally {
      setAuthenticating(false);
    }
  }

  async function authenticateLocal(event: FormEvent) {
    event.preventDefault(); setAuthenticating(true); setAuthError(""); setAuthNotice("");
    try {
      if (setupRequired) {
        await setupAdmin(credentials, setupToken.trim());
        setSetupToken("");
        setSetupRequired(false);
      } else if (authMode === "register") {
        await registerLocalUser(credentials);
        setCredentials({ ...credentials, password: "" });
        setAuthNotice(t("注册申请已提交，请等待管理员审批后登录。", "Registration submitted. Sign in after an administrator approves the account."));
        setAuthMode("login");
        return;
      }
      const secret = await loginLocalUser(credentials.username, credentials.password, language);
      const authenticatedPrincipal = await getPrincipal(secret);
      setToken(secret); setPrincipal(authenticatedPrincipal); setAuthMode("login"); setCredentials({ username: "", displayName: "", email: "", password: "" });
    } catch (cause) {
      setAuthError(cause instanceof Error ? cause.message : "Authentication failed");
    } finally { setAuthenticating(false); }
  }

  if (!token) {
    return <main className="auth-shell">
      <section className="auth-card" aria-labelledby="auth-title">
        <div className="auth-topline"><div className="brand"><img className="brand-mark" src={branding.logoDataUrl || defaultClusterLogo} alt="" aria-hidden="true" /><strong title={branding.name}>{branding.name}</strong></div><InterfacePreferences /></div>
        <h2 id="auth-title">{setupRequired ? t("创建首位管理员", "Create the first administrator") : authMode === "register" ? t("申请账户", "Request an account") : t("进入控制台", "Enter the console")}</h2>
        {!setupRequired && <div className="auth-tabs"><button type="button" className={authMode === "login" ? "active" : ""} onClick={() => setAuthMode("login")}>{t("账户登录", "Account login")}</button><button type="button" className={authMode === "register" ? "active" : ""} onClick={() => setAuthMode("register")}>{t("注册申请", "Registration")}</button><button type="button" className={authMode === "token" ? "active" : ""} onClick={() => setAuthMode("token")}>{t("令牌", "Token")}</button></div>}
        {!setupRequired && (authMode === "forgot" || authMode === "verify") ? <EmailChallengeForm key={authMode} mode={authMode} /> : authMode === "token" && !setupRequired ? <form onSubmit={authenticate}>
          <label htmlFor="admin-token">{t("访问令牌", "Access token")}</label>
          <input id="admin-token" type="password" value={tokenInput} onChange={(event) => setTokenInput(event.target.value)} autoComplete="current-password" autoFocus placeholder={t("输入访问令牌", "Enter access token")} />
          {authError && <p className="form-error" role="alert">{authError}</p>}
          <button className="primary-button" type="submit" disabled={!tokenInput || authenticating}>{authenticating ? t("正在验证…", "Verifying…") : t("登录", "Sign in")}<span aria-hidden="true">→</span></button>
        </form> : <form onSubmit={authenticateLocal}>
          <label htmlFor="username">{t("用户名", "Username")}</label><input id="username" value={credentials.username} onChange={(event) => setCredentials({ ...credentials, username: event.target.value })} minLength={3} maxLength={64} required autoFocus />
          {setupRequired && <><label htmlFor="setup-token">{t("安装凭据（主控数据目录中的 setup.token）", "Installation credential (setup.token in the controller data directory)")}</label><input id="setup-token" type="password" autoComplete="off" value={setupToken} onChange={event => setSetupToken(event.target.value)} required /></>}
          {(setupRequired || authMode === "register") && <><label htmlFor="display-name">{t("显示名称", "Display name")}</label><input id="display-name" value={credentials.displayName} onChange={(event) => setCredentials({ ...credentials, displayName: event.target.value })} maxLength={128} /></>}
          {(setupRequired || authMode === "register") && <><label htmlFor="registration-email">{t("邮箱（选填）", "Email (optional)")}</label><input id="registration-email" type="email" autoComplete="email" maxLength={254} value={credentials.email} onChange={event => setCredentials({ ...credentials, email: event.target.value })} /></>}
          <label htmlFor="password">{t("密码（至少 12 位）", "Password (at least 12 characters)")}</label><input id="password" type="password" value={credentials.password} onChange={(event) => setCredentials({ ...credentials, password: event.target.value })} minLength={12} maxLength={1024} required autoComplete={authMode === "register" || setupRequired ? "new-password" : "current-password"} />
          {authError && <p className="form-error" role="alert">{authError}</p>}{authNotice && <p className="form-notice">{authNotice}</p>}
          <button className="primary-button" type="submit" disabled={authenticating}>{authenticating ? t("处理中…", "Working…") : setupRequired ? t("创建并登录", "Create and sign in") : authMode === "register" ? t("提交审批", "Submit for approval") : t("登录", "Sign in")}<span aria-hidden="true">→</span></button>
        </form>}
        {!setupRequired && authMode === "login" && <div className="auth-help">
          <button type="button" onClick={() => setAuthMode("forgot")}>{t("忘记密码", "Forgot password")}</button>
          <button type="button" onClick={() => setAuthMode("verify")}>{t("验证邮箱", "Verify email")}</button></div>}
        <small>{authMode === "token" ? t("刷新或关闭页面后需重新登录。", "Sign in again after refreshing or closing this page.") : t("新账户需经管理员审批。", "New accounts require administrator approval.")}</small>
        {version && <div className="auth-version">{version.version}</div>}
      </section>
    </main>;
  }

  // A Record keyed by Page makes the console exhaustive by type: adding a
  // navigation entry without a matching view becomes a compile error rather
  // than a silent fall-through to the empty state.
  const isAdministrator = principal?.role === "admin";
  const canManageQueues = Boolean(principal && pagePermitted("JobSettings", principal));
  const canManageJobs = Boolean(principal && pagePermitted("Jobs", principal));
  const createJob = canManageJobs ? (seed: JobSeed) => { setJobSeed(seed); navigate("Jobs"); } : undefined;
  const canBuild = Boolean(principal?.permissions.some(permission => permission === "*" || permission === "builds.manage"));
  const pageViews: Record<Page, () => ReactNode> = {
    Overview: () => <OverviewPage token={token} isAdmin={isAdministrator} onNavigate={navigate} />,
    Topology: () => <TopologyPage token={token} />,
    Alerts: () => <AlertsPage token={token} canManage={Boolean(principal?.permissions.some((permission) => permission === "*" || permission === "nodes.manage"))} />,
    Nodes: () => <NodesPage token={token} isAdmin={isAdministrator} />,
    Enrollment: () => <EnrollmentPage token={token} />,
    Jobs: () => <JobsPage seed={jobSeed} token={token} isAdmin={isAdministrator} onOpenSettings={canManageQueues ? () => navigate("JobSettings") : undefined} />,
    JobSettings: () => <QueuesPage token={token} onBackToJobs={canManageJobs ? () => navigate("Jobs") : undefined} />,
    Builds: () => <SoftwarePage token={token} isAdmin={isAdministrator} canBuild={canBuild} onCreateJob={createJob} />,
    Storage: () => <StoragePage token={token} isAdmin={isAdministrator} />,
    Accounting: () => <AccountingPage token={token} isAdmin={isAdministrator} />,
    Terminal: () => <TerminalPage onCreateJob={createJob} token={token} isAdmin={principal?.role === "admin"} />,
    Access: () => <AccessPage token={token} />,
    Health: () => <HealthPage token={token} />,
    Profile: () => principal && <ProfilePage token={token} principal={principal} onRename={displayName => setPrincipal(current => current?.userId === principal.userId && current ? { ...current, displayName } : current)} />,
    Settings: () => principal && <SettingsPage token={token} principal={principal} onSaved={setBranding} />,
  };
  const activeSection = active === "JobSettings" ? "Jobs" : active;

  return (
    <div className="app-shell">
      <a className="skip-navigation" href="#main-content" onClick={(event) => { event.preventDefault(); document.getElementById("main-content")?.focus(); }}>{t("跳到主要内容", "Skip to main content")}</a>
      <aside className="sidebar">
        <div className="brand"><img className="brand-mark" src={branding.logoDataUrl || defaultClusterLogo} alt="" aria-hidden="true" /><div><strong title={branding.name}>{branding.name}</strong></div></div>
        <nav aria-label={t("主导航", "Primary navigation")}>
          {navigation.map(item => {
            const target = item.label === "Jobs" && canManageQueues && !canManageJobs ? "JobSettings" : item.label;
            if (!item.available || !principal || !pagePermitted(target, principal)) return null;
            const current = item.label === activeSection;
            return (
              <button className={current ? "active" : ""} key={item.label} onClick={() => navigate(target)} type="button" aria-label={language === "zh" ? item.zh : item.en} aria-current={current ? "page" : undefined} title={language === "zh" ? item.zh : item.en}>
                <WorkspaceIcon name={item.icon} /><span>{language === "zh" ? item.zh : item.en}</span>
              </button>
            );
          })}
        </nav>
        <div className="sidebar-footer">
          <small>{principal?.displayName || principal?.subject}</small>
          <strong>{version?.version ?? "development"}</strong>
          <button type="button" onClick={() => { setToken(""); setPrincipal(null); setAuthMode("login"); setTokenInput(""); setAuthError(""); setAuthNotice(""); }}>{t("退出登录", "Sign out")}</button>
        </div>
      </aside>
      <main className="main-content" id="main-content" tabIndex={-1}>
        <div className="workspace-controls" aria-label={t("界面偏好", "Interface preferences")}>
          <label className={`refresh-control${refreshError ? " refresh-control--error" : ""}`} title={refreshError || (principal?.role === "admin" ? t("设置所有节点的遥测上报间隔", "Telemetry reporting interval for all nodes") : t("遥测间隔由管理员统一设置", "Telemetry interval is managed by an administrator"))}>
            <span>{refreshSaving ? t("同步中", "Syncing") : t("遥测", "Telemetry")}</span>
            <input type="number" min={2} max={60} step={1} value={refreshDraft} disabled={principal?.role !== "admin" || refreshSaving} onChange={(event) => setRefreshDraft(event.target.value)} onBlur={() => void commitRefreshDraft()} onKeyDown={(event) => { if (event.key === "Enter") event.currentTarget.blur(); }} aria-label={t("Agent 遥测间隔（秒）", "Agent telemetry interval in seconds")} />
            <small>s</small>
          </label>
          <label className="preference-select" title={t("当前浏览器的页面刷新频率", "Page refresh frequency in this browser")}>
            <select aria-label={t("页面刷新频率", "Page refresh frequency")} value={refreshMode} onChange={event => {
              const mode = refreshModes.find(value => value === event.target.value);
              if (mode) setRefreshMode(mode);
            }}>
              <option value="auto">{t("自适应刷新", "Adaptive refresh")}</option>
              <option value="cluster">{t("跟随遥测", "Match telemetry")}</option>
              <option value="30">{t("每 30 秒", "Every 30 s")}</option>
              <option value="60">{t("每分钟", "Every minute")}</option>
              <option value="300">{t("每 5 分钟", "Every 5 min")}</option>
            </select>
          </label>
          <InterfacePreferences />
        </div>
        <PageErrorBoundary key={active} page={active} language={language}>
          <Suspense fallback={<p role="status">{t("正在加载…", "Loading…")}</p>}>
            {principal && pagePermitted(active, principal) && pageViews[active]()}
          </Suspense>
        </PageErrorBoundary>
      </main>
    </div>
  );
}

function normalizedPath(pathname: string): string {
  if (pathname === "/") return pathname;
  return pathname.replace(/\/+$/, "") || "/";
}

function isLegacyHardwarePath(path: string): boolean {
  return path === "/hardware" || (path === "/nodes" && window.location.hash === "#node-hardware");
}

function pageFromPath(pathname: string): Page | undefined {
  const path = normalizedPath(pathname);
  if (isLegacyHardwarePath(path)) return "Settings";
  if (path === "/account/email" || (path === "/settings" && new URLSearchParams(window.location.search).get("view") === "account")) return "Profile";
  if (path === advancedJobsPath || path === "/queues") return "JobSettings";
  return navigation.find(item => item.path === path)?.label;
}

function pagePath(page: Page): string {
  return page === "JobSettings" ? advancedJobsPath : navigation.find(item => item.label === page)!.path;
}

function pagePermitted(page: Page, principal: AccessPrincipal): boolean {
  if (page === "Profile") return true;
  if (page === "Settings") return principal.role === "admin";
  if (page === "Health") return principal.role === "admin";
  const permission = page === "Access" ? "access.manage"
    : page === "Terminal" ? "jobs.manage"
    : page === "Enrollment" ? "nodes.manage"
      : page === "JobSettings" ? "queues.manage"
        : page === "Jobs" ? "jobs.manage"
          : "cluster.read";
  return principal.permissions.includes("*") || principal.permissions.includes(permission);
}

function InterfacePreferences() {
  const { language, setLanguage, theme, setTheme, t } = usePreferences();
  return <div className="interface-preferences">
    <label className="preference-select"><span className="sr-only">{t("语言", "Language")}</span><select value={language} onChange={(event) => setLanguage(event.target.value as "zh" | "en")}><option value="zh">中文</option><option value="en">English</option></select></label>
    <button className="theme-toggle" type="button" onClick={() => setTheme(theme === "dark" ? "light" : "dark")} aria-label={t("切换深浅色模式", "Toggle color theme")} title={theme === "dark" ? t("切换到浅色", "Use light theme") : t("切换到深色", "Use dark theme")}><span aria-hidden="true">{theme === "dark" ? "☼" : "◐"}</span></button>
  </div>;
}
