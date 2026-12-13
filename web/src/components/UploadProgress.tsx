import { usePreferences } from "../app/preferences";
import { formatBytes } from "../lib/format";
import type { UploadState } from "../lib/upload-batch";
import "./UploadProgress.css";

export function UploadProgress({ state }: { state: UploadState }) {
  const { t } = usePreferences();
  const { phase, loaded, total, name, count, completed = 0 } = state;
  const labels = {
    preparing: t("正在准备上传", "Preparing upload"),
    sending: t("正在上传", "Uploading"),
    confirming: t("等待服务器确认", "Awaiting server confirmation"),
    done: t("上传完成", "Upload complete"),
    failed: t("上传失败", "Upload failed"),
    canceled: t("上传已取消", "Upload canceled"),
  };
  const percent = phase === "done" ? 100 : total > 0 ? Math.floor(100 * loaded / total) : undefined;
  return <div className="upload-progress" data-phase={phase}>
    <div className="upload-progress-heading">
      <strong role="status">{labels[phase]}</strong>
      {name && <span className="upload-progress-name" title={name}>{name}</span>}
      {percent !== undefined && <span className="upload-progress-percent">{percent}%</span>}
    </div>
    <progress aria-label={t("上传进度", "Upload progress")} max={100} value={percent} />
    <div className="upload-progress-detail">
      {count !== undefined && <span>{t(`已完成 ${completed}/${count} 个文件`, `${completed}/${count} files completed`)}</span>}
      {(total > 0 || phase === "done") && <span>{formatBytes(loaded)} / {formatBytes(total)}</span>}
    </div>
  </div>;
}
