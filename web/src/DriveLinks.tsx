import { useCallback, useEffect, useState } from 'react';
import { createDriveLink, linkAddress, listDriveLinks, revokeDriveLink, type DriveLink, type DriveNode } from './api';
import { formatTime } from './format';

type Props = {
  // With a node: make links to it and list its links. Without: every link the user has.
  node?: DriveNode;
  onClose: () => void;
  onToast: (message: string) => void;
};

const expiryChoices = [
  { days: 1, label: '1 天' },
  { days: 7, label: '7 天' },
  { days: 30, label: '30 天' },
  { days: 0, label: '永久' },
];

const downloadChoices = [
  { count: 0, label: '不限' },
  { count: 1, label: '1 次' },
  { count: 5, label: '5 次' },
  { count: 20, label: '20 次' },
];

async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    return false;
  }
}

function statusText(link: DriveLink): string {
  switch (link.status) {
    case 'expired':
      return '已过期';
    case 'exhausted':
      return '下载次数已用完';
    case 'missing':
      return '文件已删除或在回收站中';
    default: {
      const expiry = link.expiresAt ? `${formatTime(link.expiresAt)} 过期` : '永久有效';
      const count = link.maxDownloads > 0 ? `已下载 ${link.downloads}/${link.maxDownloads} 次` : `已下载 ${link.downloads} 次`;
      return `${expiry} · ${count}`;
    }
  }
}

export default function DriveLinks({ node, onClose, onToast }: Props) {
  const [links, setLinks] = useState<DriveLink[] | null>(null);
  const [expiresDays, setExpiresDays] = useState(7);
  const [maxDownloads, setMaxDownloads] = useState(0);
  const [withCode, setWithCode] = useState(true);
  const [created, setCreated] = useState<DriveLink | null>(null);
  const [busy, setBusy] = useState(false);

  const reload = useCallback(() => {
    listDriveLinks(node?.id)
      .then(setLinks)
      .catch((err) => onToast(err instanceof Error ? err.message : '加载外链失败'));
  }, [node?.id, onToast]);

  useEffect(reload, [reload]);

  async function create() {
    if (!node) return;
    setBusy(true);
    try {
      const link = await createDriveLink({ nodeId: node.id, expiresDays, maxDownloads, withCode });
      setCreated(link);
      reload();
    } catch (err) {
      onToast(err instanceof Error ? err.message : '创建外链失败');
    } finally {
      setBusy(false);
    }
  }

  async function revoke(link: DriveLink) {
    if (!window.confirm('撤销后这个链接立即失效，已经拿到链接的人也无法再下载。确认撤销？')) return;
    try {
      await revokeDriveLink(link.id);
      if (created?.id === link.id) setCreated(null);
      setLinks((current) => current?.filter((entry) => entry.id !== link.id) ?? null);
    } catch (err) {
      onToast(err instanceof Error ? err.message : '撤销失败');
    }
  }

  async function copyLink(link: DriveLink) {
    onToast((await copyText(linkAddress(link))) ? (link.code ? '链接已复制，提取码请单独发送' : '链接已复制') : '复制失败，请长按选择');
  }

  async function copyCode(link: DriveLink) {
    onToast((await copyText(link.code)) ? '提取码已复制' : '复制失败');
  }

  function renderLink(link: DriveLink) {
    return (
      <div key={link.id} className={`link-row${link.status === 'active' ? '' : ' inactive'}`}>
        <div className="managed-user-meta">
          {!node && <strong>{link.name || '（已删除）'}</strong>}
          {!node && link.location && <span>位于 {link.location}</span>}
          <code className="link-address">{linkAddress(link)}</code>
          <span>
            {link.code ? `提取码 ${link.code} · ` : ''}
            {statusText(link)}
          </span>
          <span>创建于 {formatTime(link.createdAt)}</span>
        </div>
        <div className="link-row-actions">
          {link.status === 'active' && (
            <button type="button" className="secondary" onClick={() => void copyLink(link)}>复制链接</button>
          )}
          <button type="button" className="danger ghost" onClick={() => void revoke(link)}>{link.status === 'active' ? '撤销' : '删除'}</button>
        </div>
      </div>
    );
  }

  return (
    <div className="sheet-backdrop" onClick={onClose}>
      <div className="sheet" role="dialog" aria-modal="true" aria-label="外链" onClick={(e) => e.stopPropagation()}>
        <div className="sheet-header">
          <h2>{node ? `外链：${node.name}` : '我的外链'}</h2>
          <button type="button" className="secondary" onClick={onClose}>关闭</button>
        </div>

        {node && (
          <section className="sheet-section">
            <p className="hint">
              拿到链接的人不用登录就能下载{node.kind === 'folder' ? '整个文件夹（.zip）' : '这个文件'}。链接是随机生成的，无法被猜到；
              请只发给需要的人，不用时随时撤销。
            </p>
            <div className="appearance-group">
              <span className="appearance-label">有效期</span>
              <div className="segmented" role="radiogroup" aria-label="有效期">
                {expiryChoices.map((choice) => (
                  <button key={choice.days} type="button" role="radio" aria-checked={expiresDays === choice.days} className={expiresDays === choice.days ? 'active' : ''} onClick={() => setExpiresDays(choice.days)}>
                    {choice.label}
                  </button>
                ))}
              </div>
            </div>
            <div className="appearance-group">
              <span className="appearance-label">最多下载</span>
              <div className="segmented" role="radiogroup" aria-label="最多下载次数">
                {downloadChoices.map((choice) => (
                  <button key={choice.count} type="button" role="radio" aria-checked={maxDownloads === choice.count} className={maxDownloads === choice.count ? 'active' : ''} onClick={() => setMaxDownloads(choice.count)}>
                    {choice.label}
                  </button>
                ))}
              </div>
            </div>
            <label className="checkbox-row">
              <input type="checkbox" checked={withCode} onChange={(e) => setWithCode(e.target.checked)} />
              <span>需要提取码（4 位，建议与链接分开发送）</span>
            </label>
            <button type="button" className="block" onClick={() => void create()} disabled={busy}>
              {busy ? '生成中…' : '生成外链'}
            </button>

            {created && (
              <div className="token-created">
                <span className="hint">新外链：</span>
                <code>{linkAddress(created)}</code>
                {created.code && (
                  <span>
                    提取码 <code>{created.code}</code>
                  </span>
                )}
                <div className="link-row-actions">
                  <button type="button" className="secondary" onClick={() => void copyLink(created)}>复制链接</button>
                  {created.code && (
                    <button type="button" className="secondary" onClick={() => void copyCode(created)}>复制提取码</button>
                  )}
                </div>
              </div>
            )}
          </section>
        )}

        <section className="sheet-section">
          {node && <h3>已有外链</h3>}
          {links === null ? (
            <div className="hint">加载中…</div>
          ) : links.length === 0 ? (
            <div className="empty">{node ? '还没有外链' : '还没有创建过外链。在网盘里点文件或文件夹的“⋯”，选“外链”即可创建。'}</div>
          ) : (
            <div className="user-list">{links.map(renderLink)}</div>
          )}
        </section>
      </div>
    </div>
  );
}
