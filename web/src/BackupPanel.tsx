import { useEffect, useRef, useState } from 'react';
import {
  backupSummary,
  closeBackup,
  leftFromLastTime,
  pauseBackup,
  pickerClosed,
  pickerOpened,
  resumeBackup,
  retryFailed,
  sendRemoved,
  useBackup,
  type BackupState,
  type BackupSummary,
} from './backup';
import { isIOS, isMobile } from './fileActions';
import { formatDay, formatDuration, formatSize } from './format';
import { notePickerOpened } from './version';

// iOS hands photos over as they are but re-encodes every video first, which can take minutes.
// Two buttons keep a pile of photos from waiting for that. HEIC is named so that iOS does not
// convert photos to JPEG (see PHOTO_ACCEPT in uploader.ts).
const PICKERS = [
  { label: '选照片', accept: 'image/heic,image/heif,image/*' },
  { label: '选视频', accept: 'video/*' },
];

const count = (n: number) => n.toLocaleString();

// Not 100% before the last file is stored.
function percentSent(backup: BackupState): number {
  return Math.min(99, Math.floor(backup.sent * 100));
}

// BackupPanel backs up the phone's photos into the drive (see backup.ts). Computers have no
// photo library to back up, so there it only shows a backup that is already going.
export default function BackupPanel({ currentUser }: { currentUser: string }) {
  const backup = useBackup();
  const [summary, setSummary] = useState<BackupSummary | null>(null);
  const settled = backup.phase === 'idle' || backup.phase === 'done';
  const hidden = !isMobile && backup.phase === 'idle';

  // Fetched again when a run starts or ends.
  useEffect(() => {
    if (hidden) return;
    const controller = new AbortController();
    backupSummary(controller.signal)
      .then(setSummary)
      .catch(() => undefined); // only shown for information
    return () => controller.abort();
  }, [hidden, settled, currentUser]);

  if (hidden) return null;
  const leftOver = backup.phase === 'idle' ? leftFromLastTime(currentUser) : 0;

  return (
    <section className="card backup-card" aria-label="备份手机相册">
      <div className="backup-head">
        <h2>备份手机相册</h2>
        {summary && summary.count > 0 && (
          <span className="hint">
            已备份 {count(summary.count)} 个{summary.latest && `，最新拍摄于 ${formatDay(summary.latest)}`}
          </span>
        )}
      </div>

      {backup.phase !== 'idle' && <BackupProgress backup={backup} />}
      {leftOver > 0 && (
        <p className="backup-note">
          上次还有 {count(leftOver)} 个没传完。再选一次同样的照片就会接着传，传过的会跳过。
          <button type="button" className="link-button" onClick={closeBackup}>不用提醒</button>
        </p>
      )}
      {backup.picking && <p className="backup-note" role="status">选好之后，手机要先准备一会儿，视频会更久。准备好会自动开始，请留在这个页面。</p>}

      <div className="backup-actions">
        {PICKERS.map(({ label, accept }) => (
          <PickButton key={label} label={label} accept={accept} primary={settled} />
        ))}
      </div>
      <p className="hint">多选没关系，传过的会自动跳过。以后手机上删了照片，网盘里的也不会跟着删。</p>

      <details className="backup-tips">
        <summary>怎么选得快，要注意什么</summary>
        <ul>
          {isIOS && <li>点“选照片”，再点“照片图库”。双指捏合把缩略图缩小，按住一张再往下滑，可以连着选几百张。</li>}
          <li>第一次照片多，建议分几次选，每次几百张。手机空间快满时再少选一些，因为选中的照片要先在手机上临时存一份。</li>
          <li>网页没法在后台传，传的时候请让这个页面开着。锁屏或切到别的 App 会暂停，回来自动接着传。</li>
          <li>如果页面被系统关掉了，再选一次同样的照片就行。</li>
          {isIOS && <li>实况照片只备份静态的那张，会动的部分传不上来。</li>}
          {isIOS && <li>视频由 iPhone 重新导出一份再交给网页，不是原文件。想留原文件，请用数据线导到电脑。</li>}
          <li>想在手机上删照片腾空间，先等这里显示“备份完成”。</li>
          {summary?.availableBytes !== undefined && <li>服务器现在还能放 {formatSize(summary.availableBytes)}。</li>}
        </ul>
      </details>
    </section>
  );
}

function PickButton({ label, accept, primary }: { label: string; accept: string; primary: boolean }) {
  const inputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    // Not in React's typings: the picker was closed without choosing anything.
    const input = inputRef.current;
    const onCancel = () => pickerClosed([]);
    input?.addEventListener('cancel', onCancel);
    return () => input?.removeEventListener('cancel', onCancel);
  }, []);

  return (
    <>
      <button
        type="button"
        className={primary ? '' : 'secondary'}
        onClick={() => {
          notePickerOpened();
          pickerOpened();
          inputRef.current?.click();
        }}
      >
        {label}
      </button>
      <input
        ref={inputRef}
        type="file"
        accept={accept}
        multiple
        hidden
        onChange={(event) => {
          pickerClosed(Array.from(event.target.files ?? []));
          event.target.value = '';
        }}
      />
    </>
  );
}

function BackupProgress({ backup }: { backup: BackupState }) {
  const { phase, failed } = backup;
  const comparing = backup.compared < backup.total;
  const running = phase === 'comparing' || phase === 'uploading';
  const percent = comparing ? Math.floor((backup.compared / backup.total) * 100) : percentSent(backup);

  let title = comparing ? '正在比对哪些没传过' : '正在备份';
  if (phase === 'paused') title = '已暂停';
  if (phase === 'done') title = failed.length > 0 ? `传完了，但有 ${count(failed.length)} 个没成功` : '备份完成';

  const results = [
    backup.uploaded > 0 && `新传 ${count(backup.uploaded)} 个（${formatSize(backup.uploadedBytes)}）`,
    backup.skipped > 0 && `跳过 ${count(backup.skipped)} 个传过的`,
  ].filter(Boolean);
  if (phase === 'done' && backup.uploaded === 0 && failed.length + backup.removed === 0) results[0] = `选的 ${count(backup.total)} 个都备份过了，不用再传`;

  return (
    <div className={`backup-progress ${phase === 'done' && failed.length > 0 ? 'incomplete' : phase}`}>
      <div className="backup-title">
        <strong>{title}</strong>
        {phase !== 'done' && <span>{comparing ? `${count(backup.compared)} / ${count(backup.total)}` : `${percent}%`}</span>}
      </div>
      {phase !== 'done' && (
        <>
          <div className="progress-track" role="progressbar" aria-label={title} aria-valuemin={0} aria-valuemax={100} aria-valuenow={percent}>
            <div className="progress-fill" style={{ width: `${percent}%` }} />
          </div>
          {!comparing && (
            <span className="backup-line">
              还剩 {count(backup.remaining)} 个，{formatSize(backup.remainingBytes)}
              {backup.secondsLeft !== null && `，${formatDuration(backup.secondsLeft)}`}
            </span>
          )}
        </>
      )}
      {results.length > 0 && <span className="backup-line">{results.join('，')}</span>}
      {backup.sending.length > 0 && <span className="backup-files">{backup.sending.join('、')}</span>}
      {backup.notice && <p className="backup-note" role="status">{backup.notice}</p>}
      {running && (
        <span className="hint">
          {backup.awake
            ? '屏幕会保持常亮。请别锁屏，也别切到别的 App；万一中断了，回到这里会自动接着传。'
            : `这台手机不让网页保持常亮，请先关掉自动锁屏${isIOS ? '（设置 → 显示与亮度 → 自动锁定 → 永不）' : ''}。万一中断了，回到这里会自动接着传。`}
        </span>
      )}

      {failed.length > 0 && (
        <details className="backup-failed">
          <summary>{count(failed.length)} 个没传上去，先别从手机上删除</summary>
          <ul>
            {failed.map((file, index) => (
              <li key={index}>{file.name}：{file.error}</li>
            ))}
          </ul>
        </details>
      )}
      {backup.removed > 0 && (
        <p className="backup-note">
          {count(backup.removed)} 个以前备份过，后来在网盘里删掉了，所以没有再传。
          <button type="button" className="link-button" onClick={sendRemoved}>重新传</button>
        </p>
      )}

      <div className="backup-actions">
        {running && <button type="button" className="secondary" onClick={pauseBackup}>暂停</button>}
        {phase === 'paused' && <button type="button" onClick={resumeBackup}>继续</button>}
        {failed.length > 0 && <button type="button" className="secondary" onClick={retryFailed}>重试没成功的</button>}
        {!running && <button type="button" className="secondary" onClick={closeBackup}>{phase === 'done' ? '知道了' : '结束'}</button>}
      </div>
    </div>
  );
}

// BackupBadge shows on the 网盘 tab how far a backup is, whichever tab is open.
export function BackupBadge() {
  const backup = useBackup();
  if (backup.phase === 'idle' || backup.phase === 'done') return null;
  let text = `备份 ${percentSent(backup)}%`;
  if (backup.phase === 'comparing') text = '比对中';
  if (backup.phase === 'paused') text = '备份已暂停';
  return <span className="count">{text}</span>;
}
