import { Terminal, type ITheme } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import { SearchAddon } from "@xterm/addon-search";
import { Unicode11Addon } from "@xterm/addon-unicode11";
import { WebLinksAddon } from "@xterm/addon-web-links";
import "@fontsource-variable/jetbrains-mono";

export const terminalFontSizes = [12, 14, 16, 18, 20, 24];
const fontKey = "xirang.terminal.fontSize";
const fallbackFont = '"Noto Sans Mono CJK SC", "SFMono-Regular", Consolas, monospace';
const terminalFont = `"JetBrains Mono Variable", ${fallbackFont}`;

// ANSI colors belong to the console palette, independent of the surrounding UI.
const palette: ITheme = {
  black: "#252b35", red: "#f27787", green: "#84d8a0", yellow: "#edc17e",
  blue: "#82b4f8", magenta: "#c8a0e8", cyan: "#7bd6df", white: "#d7dce5",
  brightBlack: "#8993a5", brightRed: "#ffa3af", brightGreen: "#b0edc0", brightYellow: "#f9dca6",
  brightBlue: "#abcfff", brightMagenta: "#e0bff5", brightCyan: "#a6ecf0", brightWhite: "#ffffff",
  selectionBackground: "#47618499", selectionInactiveBackground: "#47618466",
};

export const terminalSearchDecorations = {
  matchBackground: "#56451f", matchBorder: "#edc17e", matchOverviewRuler: "#edc17e",
  activeMatchBackground: "#365778", activeMatchBorder: "#abcfff", activeMatchColorOverviewRuler: "#abcfff",
};

export function readTerminalFontSize(): number {
  try {
    const size = Number(localStorage.getItem(fontKey));
    return terminalFontSizes.includes(size) ? size : 14;
  } catch { return 14; }
}

export function saveTerminalFontSize(size: number) {
  try { localStorage.setItem(fontKey, String(size)); } catch { /* Browser storage is optional. */ }
}

function openTerminalLink(event: MouseEvent, uri: string) {
  // Both detected URLs and OSC 8 links use the same explicit activation policy.
  if (!event.ctrlKey && !event.metaKey) return;
  try {
    const url = new URL(uri);
    if (url.protocol === "https:" || url.protocol === "http:") window.open(url.href, "_blank", "noopener,noreferrer");
  } catch { /* Ignore malformed remote output. */ }
}

export function createTerminalDisplay(element: HTMLElement, fontSize: number, linkHint: () => string) {
  const hoverLink = (_event: MouseEvent, uri: string) => { element.title = `${linkHint()}\n${uri.slice(0, 2048)}`; };
  const leaveLink = () => element.removeAttribute("title");
  const term = new Terminal({
    allowProposedApi: true, cursorBlink: true, cursorStyle: "bar", cursorInactiveStyle: "outline",
    fontSize, fontFamily: fallbackFont, lineHeight: 1.15, scrollback: 10000,
    screenReaderMode: true, minimumContrastRatio: 1, drawBoldTextInBrightColors: false,
    customGlyphs: true, rescaleOverlappingGlyphs: true,
    linkHandler: { activate: openTerminalLink, hover: hoverLink, leave: leaveLink },
  });
  const fit = new FitAddon();
  const search = new SearchAddon({ highlightLimit: 1000 });
  term.loadAddon(fit);
  term.loadAddon(search);
  term.loadAddon(new Unicode11Addon());
  term.unicode.activeVersion = "11";
  term.loadAddon(new WebLinksAddon(openTerminalLink, { hover: hoverLink, leave: leaveLink }));
  term.open(element);
  element.dataset.renderer = "dom";
  let disposed = false;
  let frame = 0;
  const fitNow = () => {
    if (disposed || !element.clientWidth || !element.clientHeight) return;
    const size = fit.proposeDimensions();
    if (size) term.resize(Math.max(20, Math.min(500, size.cols)), Math.max(5, Math.min(300, size.rows)));
  };
  const fitSize = () => {
    cancelAnimationFrame(frame);
    frame = requestAnimationFrame(fitNow);
  };
  const applyTheme = () => {
    const style = getComputedStyle(document.documentElement);
    term.options.theme = {
      ...palette, background: style.getPropertyValue("--code-bg").trim(),
      foreground: style.getPropertyValue("--code-fg").trim(),
      cursor: palette.brightBlue, cursorAccent: style.getPropertyValue("--code-bg").trim(),
    };
  };
  const themeObserver = new MutationObserver(applyTheme);
  themeObserver.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme"] });
  const observer = new ResizeObserver(fitSize);
  observer.observe(element);
  window.addEventListener("resize", fitSize);
  applyTheme();
  fitNow();
  // Change font only once it is ready, so character measurements never use an
  // unloaded webfont. A failed font download leaves a usable local fallback.
  void document.fonts.load('14px "JetBrains Mono Variable"').then((fonts) => {
    if (disposed || !fonts.length) return;
    term.options.fontFamily = terminalFont;
    fitSize();
  }).catch(() => {});
  // Optional renderer: lazy loading, initialization failure and context loss
  // must not replace the Terminal instance, its buffer or the SSH connection.
  void import("@xterm/addon-webgl").then(({ WebglAddon }) => {
    if (disposed) return;
    const addon = new WebglAddon();
    addon.onContextLoss(() => {
      addon.dispose();
      element.dataset.renderer = "dom";
      fitSize();
    });
    try {
      term.loadAddon(addon);
      element.dataset.renderer = "webgl";
      fitSize();
    } catch {
      try { addon.dispose(); } catch { /* Activation may have failed partway. */ }
    }
  }).catch(() => {});
  return {
    term, search, fitSize,
    dispose() {
      disposed = true;
      cancelAnimationFrame(frame);
      observer.disconnect(); themeObserver.disconnect();
      window.removeEventListener("resize", fitSize);
      term.dispose();
    },
  };
}
