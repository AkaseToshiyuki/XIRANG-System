import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { usePreferences } from "../app/preferences";

type Props = {
  title: string; action: string; children: ReactNode; busy: boolean; error: string;
  onCancel: () => void; onConfirm: () => void;
};

export function ConfirmClusterAction({ title, action, children, busy, error, onCancel, onConfirm }: Props) {
  const { t } = usePreferences();
  const [final, setFinal] = useState(false);
  const dialog = useRef<HTMLDialogElement>(null);
  const cancel = useRef<HTMLButtonElement>(null);
  const titleID = useId();
  useEffect(() => {
    const element = dialog.current;
    element?.showModal();
    cancel.current?.focus();
    return () => element?.close();
  }, [final]);
  const cancelButton = <button type="button" ref={cancel} className="secondary-button" disabled={busy} onClick={onCancel}>{t("取消", "Cancel")}</button>;
  return <dialog key={String(final)} className="power-confirm" ref={dialog} aria-labelledby={titleID}
    onCancel={event => { event.preventDefault(); if (!busy) onCancel(); }}>
    <h2 id={titleID}>{final ? t("最终确认", "Final confirmation") + " · " + action : title}</h2>
    {children}
    {error && <p role="alert" className="form-error">{error}</p>}
    <div className="cluster-confirm-actions">{final ? <>
      <button type="button" className="danger-button" disabled={busy} onClick={onConfirm}>{busy ? t("提交中…", "Submitting…") : action}</button>
      {cancelButton}
    </> : <>
      {cancelButton}
      <button type="button" className="secondary-button" onClick={() => setFinal(true)}>{t("继续", "Continue")}</button>
    </>}</div>
  </dialog>;
}
