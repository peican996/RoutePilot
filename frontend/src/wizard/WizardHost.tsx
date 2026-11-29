// 向导宿主：唯一的编排层。
//
// 职责边界：
//   - 所有后端调用都在这里发起（步骤组件是纯展示 + dispatch）
//   - 单点决定"什么时候可见"，避免散落各处的布尔开关
//   - 每完成一次状态迁移都落盘，保证中断可恢复
//
// 性能/稳定性约定：
//   - 异步结果只在对应步骤仍是"进行中"时才 dispatch（reducer 内二次校验），
//     晚到的响应不会覆盖用户已经离开的步骤。
//   - 应用阶段禁止关闭窗口：原生调用无法中断，谎称"已取消"只会让用户
//     以为没写入，实际却改了系统设置。

import { useCallback, useEffect, useReducer, useRef, useState } from "react";

import { errText, wizardApi } from "./api";
import { OPEN_WIZARD_EVENT } from "./events";
import {
  STEP_HINT,
  STEP_LABEL,
  STEP_ORDER,
  initialState,
  isBusy,
  nextBlockedReason,
  stepIndex,
  wizardReducer,
  type WizardState,
} from "./model";
import { IssueBox, Panel, StatusDot } from "./parts";
import ModeStep from "./steps/ModeStep";
import NetworkStep from "./steps/NetworkStep";
import ReviewStep from "./steps/ReviewStep";
import SubscribeStep from "./steps/SubscribeStep";
import "./wizard.css";

export default function WizardHost() {
  const [state, dispatch] = useReducer(wizardReducer, undefined, initialState);
  const [visible, setVisible] = useState(false);
  const [ready, setReady] = useState(false);
  const [bootError, setBootError] = useState<string | null>(null);

  // 落盘去重：同一个步骤/同一组选择只写一次，避免每次按键都落盘。
  const lastStep = useRef("");
  const lastChoice = useRef("");
  // 在途标记：状态更新是异步的，双击瞬间两次点击都会读到旧的 state，
  // 单靠 disabled 拦不住。这里用同步 ref 兜底，保证同一动作只跑一次。
  const inFlight = useRef({ check: false, apply: false, verify: false });

  // ---- 启动：读一次后端状态，决定要不要弹、从哪一步接上 ----
  const restore = useCallback(async () => {
    try {
      const info = await wizardApi.info();
      dispatch({ type: "RESTORE_PREVIOUS", info });
      setReady(true);
      setBootError(null);
      if (info.needed) setVisible(true);
    } catch (e) {
      // 读不到状态时不阻塞主界面：只在控制台留痕，并把向导保持关闭。
      console.warn("[routepilot] 读取向导状态失败", e);
      setBootError(errText(e));
      setReady(true);
    }
  }, []);

  useEffect(() => {
    void restore();
  }, [restore]);

  // 设置页手动唤起
  useEffect(() => {
    const onOpen = () => {
      void (async () => {
        try {
          await wizardApi.reset();
          await wizardApi.start();
          dispatch({ type: "RESET" });
          dispatch({ type: "START" });
          setVisible(true);
        } catch (e) {
          console.warn("[routepilot] 重置向导失败", e);
        }
      })();
    };
    window.addEventListener(OPEN_WIZARD_EVENT, onOpen);
    return () => window.removeEventListener(OPEN_WIZARD_EVENT, onOpen);
  }, []);

  // ---- 迁移即落盘 ----
  useEffect(() => {
    if (!ready) return;
    if (state.phase !== "in_progress") return;
    if (lastStep.current === state.step) return;
    lastStep.current = state.step;
    void wizardApi.setStep("in_progress", state.step).catch((e) => {
      console.warn("[routepilot] 保存向导步骤失败", e);
    });
  }, [ready, state]);

  useEffect(() => {
    if (!ready) return;
    if (state.phase === "not_started" || state.phase === "skipped") return;
    const key = `${state.steps.mode.value}|${state.steps.network.value}`;
    if (lastChoice.current === key) return;
    lastChoice.current = key;
    void wizardApi
      .saveChoice(state.steps.mode.value, state.steps.network.value)
      .catch((e) => console.warn("[routepilot] 保存向导选择失败", e));
  }, [ready, state]);

  // ---- 动作 ----

  const checkSub = useCallback(async () => {
    if (state.phase !== "in_progress") return;
    if (inFlight.current.check) return;
    const { url, insecure } = state.steps.subscribe;
    inFlight.current.check = true;
    dispatch({ type: "SUB_CHECK_BEGIN" });
    try {
      const check = await wizardApi.checkSubscription(url.trim(), insecure);
      dispatch({ type: "SUB_CHECK_DONE", check });
    } catch (e) {
      dispatch({ type: "SUB_CHECK_ABORT", error: errText(e) });
    } finally {
      inFlight.current.check = false;
    }
  }, [state]);

  const loadEnv = useCallback(async () => {
    dispatch({ type: "NET_ENV_BEGIN" });
    try {
      const env = await wizardApi.environment();
      dispatch({ type: "NET_ENV_DONE", env });
    } catch (e) {
      dispatch({ type: "NET_ENV_ABORT", error: errText(e) });
    }
  }, []);

  // 进入"网络接管"或"检查"步骤时自动做一次真实环境检查。
  useEffect(() => {
    if (!ready) return;
    if (state.phase !== "in_progress") return;
    if (state.step !== "network" && state.step !== "review") return;
    const net = state.steps.network;
    if (net.env || net.status === "checking" || net.status === "failed") return;
    void loadEnv();
  }, [ready, state, loadEnv]);

  const verify = useCallback(async () => {
    if (inFlight.current.verify) return;
    inFlight.current.verify = true;
    dispatch({ type: "VERIFY_BEGIN" });
    try {
      const health = await wizardApi.verify();
      dispatch({ type: "VERIFY_DONE", health });
      if (health.ok) {
        void wizardApi.complete().catch((e) => console.warn("[routepilot] 标记完成失败", e));
      }
    } catch (e) {
      dispatch({ type: "VERIFY_ABORT", error: errText(e) });
    } finally {
      inFlight.current.verify = false;
    }
  }, []);

  const startApply = useCallback(async () => {
    if (state.phase === "not_started" || state.phase === "skipped") return;
    if (inFlight.current.apply) return;
    const { subscribe, mode, network } = state.steps;
    inFlight.current.apply = true;
    dispatch({ type: "APPLY_BEGIN" });

    try {
      // 只有"本次新验证通过、且是新订阅"才真正写入。
      // 已存在的订阅绝不重复覆盖用户配置。
      if (subscribe.check?.ok && subscribe.check.isNew) {
        await wizardApi.subscribe(subscribe.url.trim(), subscribe.insecure);
      }
      const res = await wizardApi.apply({
        mode: mode.value,
        network: network.value,
        forceSystemProxy: network.force,
      });
      dispatch({ type: "APPLY_DONE", result: res });
      if (res.ok) await verify();
    } catch (e) {
      dispatch({ type: "APPLY_ABORT", error: errText(e) });
    } finally {
      inFlight.current.apply = false;
    }
  }, [state, verify]);

  const goNext = useCallback(() => {
    if (state.phase !== "in_progress") return;
    if (nextBlockedReason(state) !== null) return;
    if (state.step === "review") {
      void startApply();
      return;
    }
    dispatch({ type: "NEXT" });
  }, [state, startApply, loadEnv]);

  const goBack = useCallback(() => {
    dispatch({ type: "BACK" });
  }, []);

  const skipSub = useCallback(() => {
    dispatch({ type: "SUB_FORCE" });
    dispatch({ type: "NEXT" });
  }, []);

  const retry = useCallback(() => {
    if (state.phase !== "failed") return;
    if (state.fail.stage === "verify") {
      void verify();
      return;
    }
    dispatch({ type: "RETRY" });
    void startApply();
  }, [state, verify, startApply]);

  const completeAnyway = useCallback(() => {
    dispatch({ type: "COMPLETE_ANYWAY" });
    void wizardApi.complete().catch((e) => console.warn("[routepilot] 标记完成失败", e));
  }, []);

  const skipWizard = useCallback(() => {
    void wizardApi.skip().catch((e) => console.warn("[routepilot] 跳过向导失败", e));
    dispatch({ type: "SKIP" });
    setVisible(false);
  }, []);

  const closeLater = useCallback(() => {
    // 先让状态机把在途任务标成 cancelled（晚到结果会被丢弃），
    // 再记录当前步骤并关闭——下次启动从这里接上。
    dispatch({ type: "CANCEL" });
    if (state.phase === "in_progress" && !inFlight.current.apply) {
      void wizardApi.setStep("in_progress", state.step).catch(() => {});
    }
    setVisible(false);
  }, [state]);

  // Esc 关闭：应用/验证中不允许
  useEffect(() => {
    if (!visible) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      if (state.phase === "applying" || state.phase === "verifying") return;
      closeLater();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [visible, state.phase, closeLater]);

  if (!visible) return null;

  // 读状态失败：只提示一次，不阻塞主界面。
  if (bootError) {
    return (
      <div className="wz-overlay" role="dialog" aria-modal="true" aria-label="首次配置">
        <div className="wz-shell">
          <div className="wz-head">
            <div>
              <div className="wz-title">无法读取配置状态</div>
              <div className="wz-sub">{bootError}</div>
            </div>
          </div>
          <div className="wz-body">
            <IssueBox
              tone="err"
              issue={{
                code: "wizard_boot_failed",
                reason: "界面读不到后端的向导状态",
                impact: "首次配置向导暂时不可用，但主界面功能不受影响",
                fix: "先点「关闭」正常使用；需要向导时到「设置」页点「重新运行配置向导」",
                canContinue: true,
              }}
            />
          </div>
          <div className="wz-foot">
            <span />
            <div className="wz-foot-side">
              <button className="btn sm" onClick={() => setVisible(false)}>
                关闭
              </button>
              <button className="btn sm primary" onClick={() => void restore()}>
                重试
              </button>
            </div>
          </div>
        </div>
      </div>
    );
  }

  if (!ready) return null;
  if (state.phase === "not_started" || state.phase === "skipped") return null;

  const completed = state.phase === "completed";
  const failed = state.phase === "failed";
  const working = state.phase === "applying" || state.phase === "verifying";
  const busy = isBusy(state);
  const blocking = state.phase === "in_progress" ? nextBlockedReason(state) : null;
  const curIdx = completed ? STEP_ORDER.length : stepIndex(state.step);
  const isLast = state.step === "review";

  return (
    <div className="wz-overlay" role="dialog" aria-modal="true" aria-labelledby="wz-title">
      <div className="wz-shell">
        <div className="wz-head">
          <div>
            <div className="wz-title" id="wz-title">
              {completed ? "配置完成" : "首次使用配置"}
            </div>
            <div className="wz-sub">
              {completed
                ? "下面是你这次配置的结果，随时可以在「设置」页调整。"
                : STEP_HINT[state.step]}
            </div>
          </div>
          <button
            className="wz-close"
            onClick={closeLater}
            disabled={working}
            title={working ? "正在写入配置，请等待完成" : "关闭（进度会保留）"}
            aria-label="关闭向导"
          >
            ×
          </button>
        </div>

        {!completed && (
          <ol className="wz-steps">
            {STEP_ORDER.map((id, i) => {
              const cls =
                i === curIdx ? "is-active" : i < curIdx ? "is-done" : "";
              return (
                <li key={id} className={`wz-step ${cls}`}>
                  <span className="wz-step-idx">{i < curIdx ? "✓" : i + 1}</span>
                  <span className="wz-step-label">{STEP_LABEL[id]}</span>
                </li>
              );
            })}
          </ol>
        )}

        <div className="wz-body">
          {completed && <CompletedPanel state={state} />}

          {state.phase === "in_progress" && state.step === "subscribe" && (
            <SubscribeStep
              sub={state.steps.subscribe}
              dispatch={dispatch}
              onCheck={() => void checkSub()}
              onSkipSub={skipSub}
            />
          )}

          {state.phase === "in_progress" && state.step === "mode" && (
            <ModeStep
              mode={state.steps.mode}
              nodeCount={state.steps.network.env?.nodeCount ?? state.steps.subscribe.check?.nodes ?? 0}
              hasSubscription={
                !!state.steps.subscribe.check?.ok || !!state.steps.network.env?.subscriptionReady
              }
              dispatch={dispatch}
            />
          )}

          {state.phase === "in_progress" && state.step === "network" && (
            <NetworkStep
              net={state.steps.network}
              dispatch={dispatch}
              onRecheck={() => void loadEnv()}
              onElevate={() => void wizardApi.relaunchElevated()}
            />
          )}

          {!completed && state.step === "review" && (
            <ReviewStep
              sub={state.steps.subscribe}
              mode={state.steps.mode}
              net={state.steps.network}
              review={state.steps.review}
              phase={state.phase}
            />
          )}

          {/* 写入阶段的失败已由 ReviewStep 展示（带前后步骤上下文），
              这里只补"网络验证失败"的结论，避免同一条错误出现两遍。 */}
          {failed && state.fail.stage === "verify" && (
            <IssueBox issue={state.fail.issue} tone="err" />
          )}
        </div>

        <div className="wz-foot">
          <div className="wz-foot-side">
            {!completed && (
              <button
                className="btn sm"
                onClick={skipWizard}
                disabled={working}
                title="跳过向导，之后可在设置页重新运行"
              >
                跳过
              </button>
            )}
            {!completed && (
              <button className="btn sm" onClick={closeLater} disabled={working}>
                稍后继续
              </button>
            )}
            {completed && (
              <span className="wz-hint">之后不会再自动弹出</span>
            )}
          </div>

          <div className="wz-foot-side">
            {!completed && blocking && !failed && (
              <span className="wz-hint" style={{ marginRight: 4 }}>
                {blocking}
              </span>
            )}
            {working && (
              <span className="wz-status-line">
                <span className="wz-spinner" aria-hidden="true" />
                {state.phase === "applying" ? "正在应用配置" : "正在验证网络"}
              </span>
            )}

            {!completed && !working && (
              <>
                <button
                  className="btn sm"
                  onClick={goBack}
                  disabled={curIdx === 0 || busy}
                >
                  上一步
                </button>

                {failed ? (
                  <>
                    {state.fail.stage === "verify" && state.fail.issue.canContinue && (
                      <button className="btn sm" onClick={completeAnyway}>
                        仍然完成
                      </button>
                    )}
                    <button className="btn sm primary" onClick={retry}>
                      重试
                    </button>
                  </>
                ) : (
                  <button
                    className="btn sm primary"
                    onClick={goNext}
                    disabled={busy || blocking !== null}
                    title={blocking ?? undefined}
                  >
                    {isLast ? "开始配置" : "下一步"}
                  </button>
                )}
              </>
            )}

            {completed && (
              <button className="btn sm primary" onClick={() => setVisible(false)}>
                开始使用
              </button>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}

/** 完成页：只展示本次真实发生的事，不写"已为你优化"这类空话。 */
type CompletedState = Extract<WizardState, { phase: "completed" }>;

function CompletedPanel({ state }: { state: CompletedState }) {
  const apply = state.apply;
  const health = state.health;
  const skippedVerify = health === null;

  return (
    <>
      <Panel
        tone={skippedVerify ? "warn" : "ok"}
        title={
          <>
            <StatusDot status={skippedVerify ? "warning" : "success"} />
            {skippedVerify ? "配置已写入（未完成网络验证）" : "已接管成功，可以上网了"}
          </>
        }
      >
        <div className="wz-hint">
          {skippedVerify
            ? "配置已经生效，但这次没有完成网络连通性验证。建议到「连接」页随便打开一个网站确认一下。"
            : "代理链路已真实测试通过。关闭本窗口后，软件会常驻托盘继续工作。"}
        </div>
      </Panel>

      {apply && (
        <div style={{ marginTop: 12 }}>
          <div className="wz-label">本次实际执行</div>
          <div className="wz-progress">
            {(apply.steps ?? []).map((st, i) => (
              <div className="wz-progress-row" key={`${st.id}-${i}`}>
                <StatusDot status={st.status === "success" ? "success" : st.status === "skipped" ? "warning" : "failed"} />
                <span>{st.message}</span>
                <span className="wz-progress-ms">{st.elapsedMs} ms</span>
              </div>
            ))}
            {apply.kernelStarted === false && (
              <div className="wz-hint" style={{ marginTop: 4 }}>
                内核原本就在运行，本次没有重复启动。
              </div>
            )}
          </div>
        </div>
      )}

      {health && (
        <div style={{ marginTop: 12 }}>
          <div className="wz-label">网络验证</div>
          <div className="wz-progress">
            <div className="wz-progress-row">
              <StatusDot status={health.proxyOk ? "success" : "failed"} />
              <span>通过代理访问外网</span>
              <span className="wz-progress-ms">{health.proxyOk ? `${health.proxyMs} ms` : "未通过"}</span>
            </div>
            {health.node && (
              <div className="wz-progress-row">
                <StatusDot status={health.nodeDelay > 0 ? "success" : "warning"} />
                <span>当前节点 {health.node}</span>
                <span className="wz-progress-ms">
                  {health.nodeDelay > 0 ? `${health.nodeDelay} ms` : "延迟未测通"}
                </span>
              </div>
            )}
          </div>
        </div>
      )}

      <div className="wz-hint" style={{ marginTop: 14 }}>
        接下来可以做的：在「连接」页给单个程序指定走代理还是直连；关掉窗口后程序仍在托盘运行；
        遇到上不了网可以到「日志」页或重跑本向导。
      </div>
    </>
  );
}
