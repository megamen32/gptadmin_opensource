import { useId } from "react";
import { ACCESS_LEVELS, type AccessLevel } from "./accessLevels";
import "./AccessLevelPicker.css";

const appearances: Record<AccessLevel, { path: string; grants: number | null }> = {
  owner: { path: "M4 8l4 4 4-7 4 7 4-4-2 11H6z", grants: 5 },
  worker: { path: "M14 6l4 4-9 9H5v-4zM12 8l4 4", grants: 4 },
  readonly: { path: "M2 12s4-7 10-7 10 7 10 7-4 7-10 7S2 12 2 12zM12 9a3 3 0 1 0 0 6 3 3 0 0 0 0-6z", grants: 1 },
  custom: { path: "M4 6h10M18 6h2M4 12h4M12 12h8M4 18h12M20 18h0M16 4v4M10 10v4M18 16v4", grants: null },
};

export type AccessLevelPickerProps = {
  value: AccessLevel;
  onChange: (level: AccessLevel) => void;
  disabled?: boolean;
  ownerAvailable?: boolean;
  allowedLevels?: readonly string[];
  unavailableReasons?: Record<string, string>;
  layout?: "cards" | "rows";
  label?: string;
  idPrefix?: string;
};

/** Native radios retain browser keyboard navigation and a single tab stop. */
export default function AccessLevelPicker({
  value,
  onChange,
  disabled = false,
  ownerAvailable = true,
  allowedLevels,
  unavailableReasons,
  layout = "cards",
  label = "Уровень доступа",
  idPrefix,
}: AccessLevelPickerProps) {
  const instanceId = useId();
  const groupId = `${idPrefix ?? "access-level"}-${instanceId}`;

  return (
    <div className={`access-level-picker access-level-picker--${layout}`} role="radiogroup" aria-label={label}>
      {ACCESS_LEVELS.map(({ id, label: levelLabel }) => {
        const appearance = appearances[id];
        const unavailable = disabled || (id === "owner" && !ownerAvailable) || (allowedLevels !== undefined && !allowedLevels.includes(id));
        return (
          <label className={`access-level-option access-level-option--${id}`} key={id} title={unavailableReasons?.[id]}>
            <input
              className="access-level-input"
              type="radio"
              name={groupId}
              value={id}
              checked={value === id}
              disabled={unavailable}
              onChange={() => onChange(id)}
            />
            <span className="access-level-surface">
              <span className="access-level-icon" aria-hidden="true">
                <svg width="22" height="22" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2">
                  <path d={appearance.path} />
                </svg>
              </span>
              <span className="access-level-label">{levelLabel}</span>
              <span className={`access-level-dots${appearance.grants === null ? " access-level-dots--custom" : ""}`} aria-hidden="true">
                {[0, 1, 2, 3, 4].map((index) => (
                  <span key={index} className={appearance.grants !== null && index < appearance.grants ? "is-granted" : ""} />
                ))}
              </span>
              {layout === "rows" && <span className="access-level-radio-mark" aria-hidden="true" />}
            </span>
          </label>
        );
      })}
    </div>
  );
}
