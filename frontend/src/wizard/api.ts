// 向导对后端的唯一出口。
//
// 绑定是 JS 形态（未生成 .d.ts），所以这里集中做一次类型收窄：
// 上层组件拿到的是强类型返回值，避免每处 `as any` 散落。

import { svc } from "../api";
import type {
  ApplyResult,
  EnvCheck,
  HealthCheck,
  SubCheck,
  WizardInfo,
} from "./model";

// eslint-disable-next-line @typescript-eslint/no-explicit-any
const S = svc as any;

export type ApplyRequest = {
  mode: string;
  network: string;
  forceSystemProxy: boolean;
};

export const wizardApi = {
  info(): Promise<WizardInfo> {
    return S.GetWizardInfo();
  },
  start(): Promise<void> {
    return S.WizardStart();
  },
  setStep(phase: string, step: string): Promise<void> {
    return S.WizardSetStep(phase, step);
  },
  saveChoice(mode: string, network: string): Promise<void> {
    return S.WizardSaveChoice(mode, network);
  },
  complete(): Promise<void> {
    return S.WizardComplete();
  },
  skip(): Promise<void> {
    return S.WizardSkip();
  },
  reset(): Promise<void> {
    return S.WizardReset();
  },
  checkSubscription(url: string, insecure: boolean): Promise<SubCheck> {
    return S.WizardCheckSubscription(url, insecure);
  },
  subscribe(url: string, insecure: boolean): Promise<void> {
    return S.WizardSubscribe(url, insecure);
  },
  environment(): Promise<EnvCheck> {
    return S.WizardEnvironment();
  },
  apply(req: ApplyRequest): Promise<ApplyResult> {
    return S.WizardApply(req);
  },
  verify(): Promise<HealthCheck> {
    return S.WizardVerify();
  },
  relaunchElevated(): Promise<void> {
    return S.RelaunchElevated();
  },
};

/** 后端错误统一转成可读文本（Wails 抛的常常不是 Error 实例）。 */
export function errText(e: unknown): string {
  if (e instanceof Error) return e.message;
  if (typeof e === "string") return e;
  try {
    return JSON.stringify(e);
  } catch {
    return "未知错误";
  }
}
