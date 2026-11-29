// 首次启动向导的单一状态模型。
//
// 设计约束（来自任务书）：
//  1. 只有一份状态，不允许用一堆互相独立的布尔量控制流程。
//  2. 用 discriminated union 表达阶段，`phase` 是唯一判别字段。
//  3. 每个异步动作都有 loading / success / failed / cancelled 四态。
//
// 这个文件刻意不 import 任何东西：它是纯函数 + 纯类型，
// 可以被 `node --experimental-strip-types` 直接跑测试，
// 也可以在 React 里当普通模块用。
//
// 迁移表见 WIZARD-STATE.md。

export type WizardPhase =
  | "not_started"
  | "in_progress"
  | "applying"
  | "verifying"
  | "completed"
  | "skipped"
  | "failed";

export type StepId = "subscribe" | "mode" | "network" | "review";

/** 单个步骤/任务的四态 + 两个中间态。 */
export type StepStatus =
  | "idle"
  | "checking"
  | "running"
  | "success"
  | "warning"
  | "failed"
  | "cancelled";

export const STEP_ORDER: readonly StepId[] = ["subscribe", "mode", "network", "review"];

export const STEP_LABEL: Record<StepId, string> = {
  subscribe: "添加订阅",
  mode: "代理模式",
  network: "网络接管",
  review: "检查并启动",
};

export const STEP_HINT: Record<StepId, string> = {
  subscribe: "粘贴机场提供的订阅链接，程序会真实下载并检查是否可用",
  mode: "决定流量怎么走：按规则分流，还是全部走主出口",
  network: "决定用什么方式把系统流量交给本程序",
  review: "逐项确认后一次写入，任何一步失败都会如实告诉你",
};

export type ModeValue = "rule" | "global";
export type NetValue = "sysproxy" | "tun" | "none";

/** 每个异常都必须能回答：原因 / 影响 / 怎么解决 / 能不能继续。 */
export type WizardIssue = {
  code: string;
  reason: string;
  impact: string;
  fix: string;
  canContinue: boolean;
};

export type SubCheck = {
  ok: boolean;
  stage: string;
  message: string;
  detail: string;
  elapsedMs: number;
  name: string;
  nodes: number;
  groups: number;
  rules: number;
  upload: number;
  download: number;
  total: number;
  expire: number;
  isNew: boolean;
  existing: boolean;
  suggestInsecure: boolean;
  issue: WizardIssue | null;
};

export type EnvCheck = {
  admin: boolean;
  kernelState: string;
  kernelRunning: boolean;
  kernelVersion: string;
  mixedPort: number;
  oursProxyAddr: string;
  tunReady: boolean;
  tunMissing: string[] | null;
  systemProxyOn: boolean;
  systemProxyAddr: string;
  foreignProxy: string;
  subscriptionReady: boolean;
  nodeCount: number;
  currentMode: string;
  issues: WizardIssue[] | null;
};

export type ApplyStepResult = {
  id: string;
  status: string;
  message: string;
  elapsedMs: number;
};

export type ApplyResult = {
  ok: boolean;
  kernelStarted: boolean;
  kernelState: string;
  mode: string;
  network: string;
  systemProxyOn: boolean;
  tunOn: boolean;
  steps: ApplyStepResult[] | null;
  rolledBack: string[] | null;
  issue: WizardIssue | null;
};

export type HealthCheck = {
  ok: boolean;
  checkedAt: number;
  kernelApi: boolean;
  directOk: boolean;
  directMs: number;
  directErr: string;
  proxyOk: boolean;
  proxyMs: number;
  proxyErr: string;
  proxyAddr: string;
  node: string;
  nodeDelay: number;
  issues: WizardIssue[] | null;
};

export type WizardInfo = {
  needed: boolean;
  phase: string;
  step: string;
  mode: string;
  network: string;
  hasSubscription: boolean;
  subscriptionName: string;
  nodeCount: number;
  kernelRunning: boolean;
  kernelState: string;
  admin: boolean;
  completedAt: number;
};

/** 四步各自持有的数据与状态。 */
export type StepSnapshot = {
  subscribe: {
    url: string;
    status: StepStatus;
    check: SubCheck | null;
    error: string | null;
    /** 用户明确选择"跳过订阅，稍后配置" */
    force: boolean;
    /** TLS 错误时用户勾选忽略证书校验 */
    insecure: boolean;
  };
  mode: {
    value: ModeValue;
    status: StepStatus;
    error: string | null;
  };
  network: {
    value: NetValue;
    status: StepStatus;
    env: EnvCheck | null;
    error: string | null;
    /** 系统代理被别的程序占用时，用户选择覆盖 */
    force: boolean;
  };
  review: {
    status: StepStatus;
    apply: ApplyResult | null;
    health: HealthCheck | null;
    error: string | null;
  };
};

/** 除 phase 之外所有状态共享的载荷。 */
export type Snapshot = {
  step: StepId;
  steps: StepSnapshot;
  /** 顶部一句话说明（不是错误，也不是成功提示） */
  notice: string;
};

export type WizardFail = {
  /** apply = 写入系统失败；verify = 写入了但网络验证没通过 */
  stage: "apply" | "verify";
  issue: WizardIssue;
};

export type WizardState =
  | { phase: "not_started" }
  | ({ phase: "in_progress" } & Snapshot)
  | ({ phase: "applying" } & Snapshot)
  | ({ phase: "verifying" } & Snapshot)
  | ({ phase: "completed"; apply: ApplyResult | null; health: HealthCheck | null } & Snapshot)
  | { phase: "skipped" }
  | ({ phase: "failed"; fail: WizardFail; retryStep: StepId } & Snapshot);

export type WizardAction =
  | { type: "RESTORE_PREVIOUS"; info: WizardInfo }
  | { type: "START" }
  | { type: "NEXT" }
  | { type: "BACK" }
  | { type: "SKIP" }
  | { type: "RETRY" }
  | { type: "CANCEL" }
  | { type: "RESET" }
  | { type: "SUB_URL"; url: string }
  | { type: "SUB_INSECURE"; insecure: boolean }
  | { type: "SUB_CHECK_BEGIN" }
  | { type: "SUB_CHECK_DONE"; check: SubCheck }
  | { type: "SUB_CHECK_ABORT"; error: string }
  | { type: "SUB_FORCE" }
  | { type: "MODE_SET"; value: ModeValue }
  | { type: "NET_SET"; value: NetValue }
  | { type: "NET_ENV_BEGIN" }
  | { type: "NET_ENV_DONE"; env: EnvCheck }
  | { type: "NET_ENV_ABORT"; error: string }
  | { type: "NET_FORCE"; force: boolean }
  | { type: "APPLY_BEGIN" }
  | { type: "APPLY_DONE"; result: ApplyResult }
  | { type: "APPLY_ABORT"; error: string }
  | { type: "VERIFY_BEGIN" }
  | { type: "VERIFY_DONE"; health: HealthCheck }
  | { type: "VERIFY_ABORT"; error: string }
  | { type: "COMPLETE_ANYWAY" };

const GENERIC_ISSUE: WizardIssue = {
  code: "unknown",
  reason: "出现了未预期的错误",
  impact: "本次配置可能没有完成",
  fix: "重试一次；仍失败请查看「日志」页并把诊断信息反馈给开发者",
  canContinue: true,
};

export function initialSnapshot(): Snapshot {
  return {
    step: "subscribe",
    notice: "",
    steps: {
      subscribe: { url: "", status: "idle", check: null, error: null, force: false, insecure: false },
      mode: { value: "rule", status: "success", error: null },
      network: { value: "sysproxy", status: "idle", env: null, error: null, force: false },
      review: { status: "idle", apply: null, health: null, error: null },
    },
  };
}

export function initialState(): WizardState {
  return { phase: "not_started" };
}

export function stepIndex(step: StepId): number {
  return STEP_ORDER.indexOf(step);
}

export function nextStepOf(step: StepId): StepId {
  const i = stepIndex(step);
  return STEP_ORDER[Math.min(i + 1, STEP_ORDER.length - 1)];
}

export function prevStepOf(step: StepId): StepId {
  const i = stepIndex(step);
  return STEP_ORDER[Math.max(i - 1, 0)];
}

/** 订阅步骤能否进入下一步：真实校验通过，或用户明确选择跳过。 */
export function canLeaveSubscribe(snap: StepSnapshot): boolean {
  const sub = snap.subscribe;
  if (sub.check?.ok) return true;
  return sub.force && sub.status === "warning";
}

/**
 * NEXT 的门槛。返回 null 表示可以走，否则返回阻止原因。
 * 这里集中判断，避免每个步骤组件各写一份 enabled 逻辑。
 */
export function nextBlockedReason(state: WizardState): string | null {
  if (state.phase !== "in_progress") return "当前阶段不能前进";
  const s = state.steps;
  switch (state.step) {
    case "subscribe":
      if (s.subscribe.status === "checking") return "正在验证订阅，请稍候";
      if (canLeaveSubscribe(s)) return null;
      if (s.subscribe.url.trim() === "") return "请先填写订阅地址";
      return "订阅还没通过验证，可点「验证」或选择稍后配置";
    case "mode":
      return null;
    case "network":
      if (s.network.status === "checking") return "正在检查运行环境，请稍候";
      return null;
    case "review":
      if (s.review.status === "running") return "正在应用配置，请稍候";
      return null;
    default:
      return null;
  }
}

/**
 * 唯一的状态迁移函数。
 *
 * 一条重要约定：任何异步结果只在对应步骤仍是"进行中"时才被采纳。
 * 晚到的响应（用户已经返回/跳过）会被丢弃，这就是 cancelled 的落地方式。
 */
export function wizardReducer(state: WizardState, action: WizardAction): WizardState {
  switch (action.type) {
    case "RESTORE_PREVIOUS": {
      const info = action.info;
      if (!info.needed) {
        if (info.phase === "completed") {
          return {
            phase: "completed",
            apply: null,
            health: null,
            ...initialSnapshot(),
            step: "review",
          };
        }
        if (info.phase === "skipped") return { phase: "skipped" };
        return { phase: "not_started" };
      }
      const snap = initialSnapshot();
      const step = (STEP_ORDER as readonly string[]).includes(info.step)
        ? (info.step as StepId)
        : "subscribe";
      snap.step = step;
      if (info.mode === "global" || info.mode === "rule") {
        snap.steps.mode.value = info.mode;
      }
      if (info.network === "sysproxy" || info.network === "tun" || info.network === "none") {
        snap.steps.network.value = info.network;
      }
      // 崩溃时可能停在 applying/verifying：不假装还在进行，
      // 回到对应步骤让用户重新点「开始配置」（后端是幂等的）。
      return { phase: "in_progress", ...snap };
    }

    case "START":
      return { phase: "in_progress", ...initialSnapshot() };

    case "RESET":
      return initialState();

    case "SKIP":
      if (state.phase !== "in_progress") return state;
      return { phase: "skipped" };

    case "CANCEL": {
      // 原生调用无法真正中断，所以 CANCEL 的语义是：
      // 「不再等待这次结果」——把进行中的步骤标成 cancelled，
      // 之后到达的响应会因为状态不是 checking/running 而被丢弃。
      if (state.phase === "in_progress" || state.phase === "failed") {
        const steps = cloneSteps(state.steps);
        if (steps.subscribe.status === "checking") steps.subscribe.status = "cancelled";
        if (steps.network.status === "checking") steps.network.status = "cancelled";
        if (steps.review.status === "running") steps.review.status = "cancelled";
        return { ...state, steps };
      }
      if (state.phase === "applying" || state.phase === "verifying") {
        return { phase: "in_progress", ...snapshotOf(state) };
      }
      return state;
    }

    case "NEXT": {
      if (state.phase !== "in_progress") return state;
      if (nextBlockedReason(state) !== null) return state;
      const cur = state.step;
      if (cur === "review") return state; // 由 START_APPLY 触发
      const target = nextStepOf(cur);
      return { phase: "in_progress", step: target, steps: cloneSteps(state.steps), notice: "" };
    }

    case "BACK": {
      if (state.phase !== "in_progress" && state.phase !== "failed") return state;
      const cur = state.step;
      if (stepIndex(cur) === 0) {
        // 第一步再往回就是关闭向导（保留进度）
        return state;
      }
      // 离开正在检查的步骤：把该步骤标记为 cancelled，晚到的结果会被丢弃。
      const steps = cloneSteps(state.steps);
      if (cur === "subscribe" && steps.subscribe.status === "checking") {
        steps.subscribe.status = "cancelled";
      }
      if (cur === "network" && steps.network.status === "checking") {
        steps.network.status = "cancelled";
      }
      return {
        phase: "in_progress",
        step: prevStepOf(cur),
        steps,
        notice: "",
      };
    }

    case "RETRY": {
      if (state.phase !== "failed") return state;
      const steps = cloneSteps(state.steps);
      if (state.fail.stage === "apply") {
        steps.review = { status: "idle", apply: steps.review.apply, health: steps.review.health, error: null };
      } else {
        steps.review = { status: "idle", apply: steps.review.apply, health: steps.review.health, error: null };
      }
      return { phase: "in_progress", step: state.retryStep, steps, notice: "" };
    }

    case "SUB_URL": {
      if (state.phase !== "in_progress") return state;
      const steps = cloneSteps(state.steps);
      // 改了地址就作废上一次结果，避免"地址变了但结论还在"。
      steps.subscribe = {
        ...steps.subscribe,
        url: action.url,
        status: "idle",
        check: null,
        error: null,
        force: false,
      };
      return { phase: "in_progress", step: "subscribe", steps, notice: "" };
    }

    case "SUB_INSECURE": {
      if (state.phase !== "in_progress") return state;
      const steps = cloneSteps(state.steps);
      // 保留上一次的结论：错误面板与"忽略证书校验"勾选框要一直可见，
      // 只是把状态退回 idle，让 NEXT 重新被挡住，等用户再点一次验证。
      steps.subscribe = {
        ...steps.subscribe,
        insecure: action.insecure,
        status: "idle",
        error: null,
      };
      return { ...state, steps } as WizardState;
    }

    case "SUB_CHECK_BEGIN": {
      if (state.phase !== "in_progress") return state;
      const steps = cloneSteps(state.steps);
      steps.subscribe = { ...steps.subscribe, status: "checking", error: null, check: null };
      return { phase: "in_progress", step: "subscribe", steps, notice: "" };
    }

    case "SUB_CHECK_DONE": {
      if (state.phase !== "in_progress") return state;
      if (state.steps.subscribe.status !== "checking") return state; // 晚到结果丢弃
      const steps = cloneSteps(state.steps);
      steps.subscribe = {
        ...steps.subscribe,
        check: action.check,
        status: action.check.ok ? "success" : "failed",
        error: null,
      };
      return { ...state, steps } as WizardState;
    }

    case "SUB_CHECK_ABORT": {
      if (state.phase !== "in_progress") return state;
      if (state.steps.subscribe.status !== "checking") return state;
      const steps = cloneSteps(state.steps);
      steps.subscribe = { ...steps.subscribe, status: "failed", error: action.error };
      return { ...state, steps } as WizardState;
    }

    case "SUB_FORCE": {
      if (state.phase !== "in_progress") return state;
      const steps = cloneSteps(state.steps);
      steps.subscribe = { ...steps.subscribe, force: true, status: "warning" };
      return { ...state, steps } as WizardState;
    }

    case "MODE_SET": {
      if (state.phase !== "in_progress") return state;
      const steps = cloneSteps(state.steps);
      const noNodes = (steps.network.env?.nodeCount ?? 0) === 0;
      steps.mode = {
        value: action.value,
        status: action.value === "global" && noNodes ? "warning" : "success",
        error: null,
      };
      return { ...state, steps } as WizardState;
    }

    case "NET_SET": {
      if (state.phase !== "in_progress") return state;
      const steps = cloneSteps(state.steps);
      steps.network = {
        ...steps.network,
        value: action.value,
        status: steps.network.env ? "success" : "idle",
        force: false,
      };
      return { ...state, steps } as WizardState;
    }

    case "NET_ENV_BEGIN": {
      if (state.phase !== "in_progress") return state;
      const steps = cloneSteps(state.steps);
      steps.network = { ...steps.network, status: "checking", error: null };
      return { phase: "in_progress", step: "network", steps, notice: "" };
    }

    case "NET_ENV_DONE": {
      if (state.phase !== "in_progress") return state;
      if (state.steps.network.status !== "checking") return state; // 晚到结果丢弃
      const steps = cloneSteps(state.steps);
      const env = action.env;
      const hasBlocking = (env.issues ?? []).some((i) => !i.canContinue);
      let status: StepStatus = "success";
      if (hasBlocking) status = "failed";
      else if ((env.issues ?? []).length > 0) status = "warning";
      // 选中的方式本身不可用，直接降级为警告并给出替代建议。
      if (steps.network.value === "tun" && !env.tunReady) status = "warning";
      steps.network = { ...steps.network, env, status, error: null };
      if (steps.mode.value === "global" && env.nodeCount === 0) {
        steps.mode.status = "warning";
      }
      return { ...state, steps } as WizardState;
    }

    case "NET_ENV_ABORT": {
      if (state.phase !== "in_progress") return state;
      if (state.steps.network.status !== "checking") return state;
      const steps = cloneSteps(state.steps);
      steps.network = { ...steps.network, status: "failed", error: action.error };
      return { ...state, steps } as WizardState;
    }

    case "NET_FORCE": {
      if (state.phase !== "in_progress") return state;
      const steps = cloneSteps(state.steps);
      steps.network = { ...steps.network, force: action.force };
      return { ...state, steps } as WizardState;
    }

    case "APPLY_BEGIN": {
      if (state.phase !== "in_progress" && state.phase !== "failed") return state;
      if (state.step !== "review") return state;
      const steps = cloneSteps(state.steps);
      steps.review = { ...steps.review, status: "running", error: null };
      const snap = { ...snapshotOf(state), steps, step: "review" as StepId };
      return { phase: "applying", ...snap };
    }

    case "APPLY_DONE": {
      if (state.phase !== "applying") return state;
      const steps = cloneSteps(state.steps);
      steps.review = {
        status: action.result.ok ? "success" : "failed",
        apply: action.result,
        health: null,
        error: action.result.ok ? null : null,
      };
      if (!action.result.ok) {
        return {
          phase: "failed",
          fail: { stage: "apply", issue: action.result.issue ?? GENERIC_ISSUE },
          retryStep: "review",
          ...snapshotOf(state),
          steps,
        };
      }
      return { phase: "verifying", ...snapshotOf(state), steps };
    }

    case "APPLY_ABORT": {
      if (state.phase !== "applying") return state;
      const steps = cloneSteps(state.steps);
      steps.review = { ...steps.review, status: "failed", error: action.error };
      return {
        phase: "failed",
        fail: {
          stage: "apply",
          issue: { ...GENERIC_ISSUE, reason: action.error, fix: "重试一次；若反复失败请查看日志" },
        },
        retryStep: "review",
        ...snapshotOf(state),
        steps,
      };
    }

    case "VERIFY_BEGIN": {
      if (state.phase !== "verifying" && state.phase !== "failed") return state;
      const steps = cloneSteps(state.steps);
      steps.review = { ...steps.review, status: "running", error: null };
      return { phase: "verifying", ...snapshotOf(state), steps };
    }

    case "VERIFY_DONE": {
      if (state.phase !== "verifying") return state;
      const steps = cloneSteps(state.steps);
      steps.review = { ...steps.review, health: action.health, status: action.health.ok ? "success" : "failed" };
      if (!action.health.ok) {
        const issue =
          (action.health.issues ?? [])[0] ?? {
            code: "verify_failed",
            reason: "网络连通性验证未通过",
            impact: "配置已写入，但通过代理访问外网还不通",
            fix: "换一个节点后点「重新验证」，或继续完成稍后在「诊断」页排查",
            canContinue: true,
          };
        return {
          phase: "failed",
          fail: { stage: "verify", issue },
          retryStep: "review",
          ...snapshotOf(state),
          steps,
        };
      }
      return {
        phase: "completed",
        apply: steps.review.apply,
        health: action.health,
        ...snapshotOf(state),
        steps,
      };
    }

    case "VERIFY_ABORT": {
      if (state.phase !== "verifying") return state;
      const steps = cloneSteps(state.steps);
      steps.review = { ...steps.review, status: "failed", error: action.error };
      return {
        phase: "failed",
        fail: {
          stage: "verify",
          issue: { ...GENERIC_ISSUE, reason: action.error, fix: "点「重新验证」再试一次" },
        },
        retryStep: "review",
        ...snapshotOf(state),
        steps,
      };
    }

    case "COMPLETE_ANYWAY": {
      // 只允许在 verify 阶段失败、且问题标了 canContinue 时使用。
      if (state.phase !== "failed" || state.fail.stage !== "verify") return state;
      const steps = cloneSteps(state.steps);
      steps.review = { ...steps.review, status: "warning" };
      return {
        phase: "completed",
        apply: steps.review.apply,
        health: steps.review.health,
        ...snapshotOf(state),
        steps,
      };
    }

    default:
      return state;
  }
}

function snapshotOf(state: WizardState): Snapshot {
  if (state.phase === "not_started" || state.phase === "skipped") return initialSnapshot();
  return { step: state.step, steps: state.steps, notice: state.notice };
}

/** 浅拷贝每个步骤对象，保证 reducer 不修改入参。 */
function cloneSteps(steps: StepSnapshot): StepSnapshot {
  return {
    subscribe: { ...steps.subscribe },
    mode: { ...steps.mode },
    network: { ...steps.network },
    review: { ...steps.review },
  };
}

/** 供 UI 判断"当前步骤是否处在异步进行中"。 */
export function isBusy(state: WizardState): boolean {
  if (state.phase === "applying" || state.phase === "verifying") return true;
  if (state.phase === "in_progress") {
    const s = state.steps;
    return (
      s.subscribe.status === "checking" ||
      s.network.status === "checking" ||
      s.review.status === "running"
    );
  }
  return false;
}

/** 把字节数转人类可读，向导内部自用（避免依赖主界面 utils 造成循环）。 */
export function fmtBytes(n: number): string {
  if (!n || n <= 0) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i += 1;
  }
  return `${v >= 100 || i === 0 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
}

/** 订阅到期时间（后端给 Unix 秒；0 表示不限期）。 */
export function fmtExpire(ts: number): string {
  if (!ts) return "不限期";
  const ms = ts < 1e12 ? ts * 1000 : ts;
  const d = new Date(ms);
  if (Number.isNaN(d.getTime())) return "未知";
  const days = Math.ceil((ms - Date.now()) / 86400000);
  const text = `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(
    d.getDate(),
  ).padStart(2, "0")}`;
  if (days < 0) return `${text}（已过期）`;
  return `${text}（剩 ${days} 天）`;
}
