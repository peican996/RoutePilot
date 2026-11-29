// 第四步：检查配置并启动。
//
// 这里刻意把两件事分开显示：
//   ① 配置写入（内核 / 模式 / 接管）—— 每步的真实结果
//   ② 网络验证（直连基线 / 代理链路 / 节点延迟）—— 真正能不能上网
// 绝不用 ① 的成功去暗示 ② 的成功。

import type { StepSnapshot, WizardPhase } from "../model";
import { Busy, IssueBox, Kv, Panel, StatusDot } from "../parts";

type Props = {
  sub: StepSnapshot["subscribe"];
  mode: StepSnapshot["mode"];
  net: StepSnapshot["network"];
  review: StepSnapshot["review"];
  phase: WizardPhase;
};

const STEP_NAMES: Record<string, string> = {
  kernel: "启动内核",
  mode: "设置代理模式",
  network: "建立网络接管",
};

function stepDot(status: string) {
  if (status === "success") return "success" as const;
  if (status === "failed") return "failed" as const;
  if (status === "skipped") return "warning" as const;
  return "idle" as const;
}

export default function ReviewStep({ sub, mode, net, review, phase }: Props) {
  const check = sub.check;
  const env = net.env;
  const apply = review.apply;
  const health = review.health;

  const subText = check?.ok
    ? `${check.name || "订阅"} · ${check.nodes} 个节点`
    : sub.force
      ? "已跳过（稍后可在「节点」页添加）"
      : "未配置";

  const modeText = mode.value === "global" ? "全局模式（全部流量走主出口）" : "规则模式（按规则分流）";

  const netText =
    net.value === "sysproxy"
      ? `系统代理 · ${env?.oursProxyAddr || "127.0.0.1:…"}`
      : net.value === "tun"
        ? "TUN 模式（IP 层接管全部流量）"
        : "暂不接管";

  const busy = phase === "applying" || phase === "verifying";

  return (
    <>
      <p className="wz-lead">
        确认下面三项后点右下角「开始配置」。写入过程中会真实启动内核、切换模式并接管网络，
        每一步的结果都会显示在这里。
      </p>

      <Kv k="订阅" v={subText} />
      <Kv k="模式" v={modeText} />
      <Kv k="接管" v={netText} />
      <Kv
        k="权限"
        v={env ? (env.admin ? "管理员（TUN 可用）" : "普通用户（仅系统代理）") : "未检查"}
      />

      {net.value === "tun" && env && !env.tunReady && (
        <IssueBox
          issue={{
            code: "tun_not_ready",
            reason: "TUN 当前不可用",
            impact: "开始配置时会在「建立网络接管」这一步失败，并自动回滚",
            fix: "返回上一步改用系统代理，或以管理员重启后再来",
            canContinue: true,
          }}
        />
      )}

      {net.value === "sysproxy" && env?.foreignProxy && !net.force && (
        <IssueBox
          issue={{
            code: "foreign_proxy_unconfirmed",
            reason: "系统代理正被其他程序占用，你还没有确认覆盖",
            impact: "开始配置会被拒绝，不会动那个程序的设置",
            fix: "返回上一步勾选「仍然让 RoutePilot 接管」，或先退出那个程序",
            canContinue: true,
          }}
        />
      )}

      {/* ---- 写入进度：真实结果，逐条来自后端 ---- */}
      {(apply || busy) && (
        <>
          <div className="wz-label" style={{ marginTop: 16, marginBottom: 2 }}>
            配置写入
          </div>
          <div className="wz-progress" aria-live="polite">
            {(apply?.steps ?? []).map((st, i) => (
              <div className="wz-progress-row" key={`${st.id}-${i}`}>
                <StatusDot status={stepDot(st.status)} />
                <span>{STEP_NAMES[st.id] ?? st.id}</span>
                <span className="wz-hint" style={{ flex: 1, minWidth: 0 }}>
                  {st.message}
                </span>
                <span className="wz-progress-ms">{st.elapsedMs} ms</span>
              </div>
            ))}
            {phase === "applying" && (
              <div className="wz-progress-row">
                <span className="wz-dot wz-dot--busy" aria-hidden="true" />
                <Busy text={apply ? "正在验证网络…" : "正在写入配置…"} />
              </div>
            )}
          </div>
          {apply && (apply.rolledBack ?? []).length > 0 && (
            <Panel tone="warn" title={<><StatusDot status="warning" />已自动回滚</>}>
              <div className="wz-hint">
                本次改动未生效，已撤回：{(apply.rolledBack ?? []).join("、")}。
                系统网络设置已恢复到配置前的状态。
              </div>
            </Panel>
          )}
          {apply?.issue && <IssueBox issue={apply.issue} tone="err" />}
        </>
      )}

      {/* ---- 网络验证：只有真的通才算通过 ---- */}
      {phase === "verifying" && !health && (
        <Panel tone="ok" title={<Busy text="正在真实发起网络请求验证代理链路…" />}>
          <div className="wz-hint">
            会分别测试直连基线、走本地代理端口、以及当前节点的延迟。
          </div>
        </Panel>
      )}

      {health && (
        <>
          <div className="wz-label" style={{ marginTop: 16, marginBottom: 2 }}>
            网络验证
          </div>
          <Panel
            tone={health.ok ? "ok" : "err"}
            title={
              <>
                <StatusDot status={health.ok ? "success" : "failed"} />
                {health.ok ? "代理链路已连通" : "代理链路未通过验证"}
              </>
            }
          >
            <Kv
              k="内核接口"
              v={
                <>
                  <StatusDot status={health.kernelApi ? "success" : "failed"} />
                  {health.kernelApi ? "可访问" : "无响应"}
                </>
              }
            />
            <Kv
              k="直连基线"
              v={
                health.directOk ? (
                  <>可上网 · {health.directMs} ms</>
                ) : (
                  <>不通 · {health.directErr || "未知原因"}</>
                )
              }
            />
            <Kv
              k="代理链路"
              v={
                health.proxyOk ? (
                  <>可上网 · {health.proxyMs} ms</>
                ) : (
                  <>不通 · {health.proxyErr || "未知原因"}</>
                )
              }
            />
            {health.node && (
              <Kv
                k="当前节点"
                v={
                  <>
                    {health.node}
                    {health.nodeDelay > 0 ? ` · ${health.nodeDelay} ms` : " · 延迟未测通"}
                  </>
                }
              />
            )}
            {!health.directOk && !health.proxyOk && (
              <div className="wz-hint" style={{ marginTop: 6 }}>
                直连和代理都不通，通常是本机网络本身有问题（Wi-Fi、认证页、网线），
                不一定是代理配置错了。
              </div>
            )}
          </Panel>
        </>
      )}
    </>
  );
}
