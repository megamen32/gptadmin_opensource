import { useEffect, useId, useRef, type ReactNode } from "react";

/** Native modal semantics provide focus trapping, Escape and focus restoration. */
export default function V2Dialog({ title, children, onClose, busy = false }: { title: string; children: ReactNode; onClose: () => void; busy?: boolean }) {
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  useEffect(() => {
    const dialog = ref.current;
    const previous = document.activeElement;
    if (dialog && !dialog.open) {
      if (typeof dialog.showModal === "function") dialog.showModal();
      else dialog.setAttribute("open", "");
    }
    return () => { if (previous instanceof HTMLElement && previous.isConnected) previous.focus(); };
  }, []);
  return <dialog ref={ref} className="v2-dialog" aria-labelledby={titleId} aria-modal="true" aria-busy={busy}
    onCancel={(event) => { event.preventDefault(); if (!busy) onClose(); }}>
    <div className="v2-dialog-inner">
      <header className="v2-dialog-header"><h2 id={titleId}>{title}</h2><button className="v2-icon-button" type="button" aria-label="Закрыть" disabled={busy} onClick={onClose}>×</button></header>
      {children}
    </div>
  </dialog>;
}
