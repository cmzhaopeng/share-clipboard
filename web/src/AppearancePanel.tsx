import { useRef, useState } from 'react';
import { accents, applyAppearance, loadAppearance, saveAppearance, themes, type Appearance } from './theme';

// Theme, accent color and text size for this device.
export default function AppearancePanel() {
  const [appearance, setAppearance] = useState<Appearance>(loadAppearance);
  const latest = useRef(appearance);

  function update(patch: Partial<Appearance>) {
    const next = { ...latest.current, ...patch };
    latest.current = next;
    setAppearance(next);
    saveAppearance(next);
    applyAppearance(next);
  }

  return (
    <section className="sheet-section">
      <h3>外观</h3>
      <p className="hint">只对当前设备生效。</p>

      <div className="appearance-group">
        <span className="appearance-label" id="theme-label">主题</span>
        <div className="theme-grid" role="radiogroup" aria-labelledby="theme-label">
          {themes.map((theme) => (
            <button
              key={theme.id}
              type="button"
              role="radio"
              aria-checked={appearance.theme === theme.id}
              className="theme-option"
              onClick={() => update({ theme: theme.id })}
            >
              <span className="theme-preview" style={{ background: theme.bg }} aria-hidden="true">
                {theme.id !== 'auto' && (
                  <span className="theme-preview-card" style={{ background: theme.surface }}>
                    <i style={{ background: theme.text, opacity: 0.85 }} />
                    <i style={{ background: 'var(--accent)' }} />
                  </span>
                )}
              </span>
              {theme.label}
            </button>
          ))}
        </div>
      </div>

      <div className="appearance-group">
        <span className="appearance-label" id="accent-label">
          强调色 · {accents.find((accent) => accent.id === appearance.accent)?.label}
        </span>
        <div className="accent-row" role="radiogroup" aria-labelledby="accent-label">
          {accents.map((accent) => (
            <button
              key={accent.id}
              type="button"
              role="radio"
              aria-checked={appearance.accent === accent.id}
              aria-label={accent.label}
              title={accent.label}
              className="accent-option"
              style={{ background: accent.color }}
              onClick={() => update({ accent: accent.id })}
            />
          ))}
        </div>
      </div>

      <div className="appearance-group">
        <span className="appearance-label" id="size-label">文字大小</span>
        <div className="segmented" role="radiogroup" aria-labelledby="size-label">
          {(['normal', 'large'] as const).map((size) => (
            <button
              key={size}
              type="button"
              role="radio"
              aria-checked={appearance.size === size}
              className={appearance.size === size ? 'active' : ''}
              onClick={() => update({ size })}
            >
              {size === 'normal' ? '标准' : '较大'}
            </button>
          ))}
        </div>
      </div>
    </section>
  );
}
