// 向导内部复用的展示件。刻意不依赖主界面的 components/，
// 保证向导可以被独立删除或替换而不牵连其他页面。

import type { ReactNode } from "react";

import type { StepStatus, WizardIssue } from "./model";

/** 状态圆点：把 7 种步骤状态映射成 4 种视觉。 */
export function StatusDot({ status }: { status: StepStatus }) {
  const cls =
    status === "success"
      ? "ok"
      : status === "warning"
        ? "warn"
        : status === "failed"
          ? "err"
          : status === "checking" || status === "running"
            ? "busy"
            : "idle";
  return <span className={`wz-dot wz-dot--${cls}`} aria-hidden="true" />;
}

export function statusText(status: StepStatus): string {
  switch (status) {
    case "checking":
      return "检查中";
    case "running":
      return "进行中";
    case "success":
      return "通过";
    case "warning":
      return "需注意";
    case "failed":
      return "失败";
    case "cancelled":
      return "已取消";
    default:
      return "待开始";
  }
}

/**
 * 异常四段式。
 *
 * 这是本向导对「错误提示」的硬约定：任何失败都必须同时给出
 * 原因、影响、解决办法，以及是否允许继续。缺一项都不算合格提示。
 */
export function IssueBox({ issue, tone = "warn" }: { issue: WizardIssue; tone?: "warn" | "err" }) {
  return (
    <div className={`wz-panel wz-panel--${tone === "err" ? "err" : "warn"}`} role="alert">
      <div className="wz-panel-title">
        <StatusDot status="warning" />
        {issue.reason}
      </div>
      <div className="wz-issue">
        <div>
          <span className="wz-issue-k">影响：</span>
          <span className="wz-issue-v">{issue.impact}</span>
        </div>
        <div>
          <span className="wz-issue-k">解决：</span>
          <span className="wz-issue-v">{issue.fix}</span>
        </div>
        <div>
          <span className="wz-issue-k">能否继续：</span>
          <span className="wz-issue-v">{issue.canContinue ? "可以，但可能缺功能" : "不能，必须先解决"}</span>
          <code> {issue.code}</code>
        </div>
      </div>
    </div>
  );
}

export function Panel({
  tone,
  title,
  children,
}: {
  tone: "ok" | "warn" | "err";
  title: ReactNode;
  children?: ReactNode;
}) {
  return (
    <div className={`wz-panel wz-panel--${tone}`}>
      <div className="wz-panel-title">{title}</div>
      {children}
    </div>
  );
}

export function Kv({ k, v }: { k: string; v: ReactNode }) {
  return (
    <div className="wz-kv">
      <span className="wz-kv-k">{k}</span>
      <span className="wz-kv-v">{v}</span>
    </div>
  );
}

export function Busy({ text }: { text: string }) {
  return (
    <span className="wz-status-line">
      <span className="wz-spinner" aria-hidden="true" />
      {text}
    </span>
  );
}
