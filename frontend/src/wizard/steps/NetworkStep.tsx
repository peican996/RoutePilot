// 第三步：网络接管方式。
//
// 所有判断都来自 WizardEnvironment 的真实检测（权限、wintun.dll、
// 注册表里当前是谁在接管），没有任何"默认认为可用"的假设。

import type { Dispatch } from "react";

import type { NetValue, StepSnapshot, WizardAction } from "../model";
import { Busy, IssueBox, Kv, Panel, StatusDot } from "../parts";

type Props = {
  net: StepSnapshot["network"];
  dispatch: Dispatch<WizardAction>;
  onRecheck: () => void;
  onElevate: () => void;
};

const OPTIONS: Array<{
  id: NetValue;
  title: string;
  desc: string;
  rec?: boolean;
}> = [
  {
    id: "sysproxy",
    title: "系统代理",
    desc: "只接管读取系统代理设置的程序（浏览器、微信等）。不需要管理员权限，最省事。",
    rec: true,
  },
  {
    id: "tun",
    title: "TUN 模式",
    desc: "在 IP 层接管全部流量，包括不认系统代理的游戏和命令行工具。需要管理员权限。",
  },
  {
    id: "none",
    title: "暂不接管",
    desc: "只保存配置，不改变系统网络设置。之后可以在设置页手动开启。",
  },
];

export default function NetworkStep({ net, dispatch, onRecheck, onElevate }: Props) {
  const env = net.env;
  const checking = net.status === "checking";
  const tunBlocked = !!env && !env.tunReady;

  return (
    <>
      <p className="wz-lead">
        决定用什么方式把系统流量交给本程序。两种方式互斥，切换时会先撤回另一种，
        不会出现流量被代理两遍的情况。
      </p>

      {checking && (
        <Panel tone="ok" title={<Busy text="正在检查权限、驱动与系统代理状态…" />}>
          <div className="wz-hint">这一步只读取状态，不会修改任何系统设置。</div>
        </Panel>
      )}

      {!checking && net.error && (
        <IssueBox
          tone="err"
          issue={{
            code: "env_check_error",
            reason: net.error,
            impact: "无法确认 TUN 是否可用",
            fix: "点「重新检查」；仍失败可以先选系统代理",
            canContinue: true,
          }}
        />
      )}

      <div className="wz-options" role="radiogroup" aria-label="网络接管方式">
        {OPTIONS.map((o) => {
          const disabled = o.id === "tun" && tunBlocked && net.value !== "tun";
          return (
            <button
              key={o.id}
              type="button"
              role="radio"
              aria-checked={net.value === o.id}
              className={`wz-option ${net.value === o.id ? "is-on" : ""}`}
              onClick={() => dispatch({ type: "NET_SET", value: o.id })}
              disabled={disabled}
              title={disabled ? "当前环境不支持 TUN（需要管理员权限与驱动）" : undefined}
            >
              <span className="wz-radio" aria-hidden="true" />
              <span className="wz-option-main">
                <span className="wz-option-title">
                  {o.title}
                  {o.rec && <span className="wz-tag wz-tag--rec">推荐</span>}
                  {o.id === "tun" && tunBlocked && (
                    <span className="wz-tag wz-tag--warn">当前不可用</span>
                  )}
                  {o.id === "tun" && env?.admin && env.tunReady && (
                    <span className="wz-tag">已具备条件</span>
                  )}
                </span>
                <span className="wz-option-desc">{o.desc}</span>
              </span>
            </button>
          );
        })}
      </div>

      {/* 选了 TUN 但环境不满足：把原因和解决办法直接摊开，并提供提权入口 */}
      {net.value === "tun" && env && !env.tunReady && (
        <>
          <IssueBox
            issue={{
              code: !env.admin ? "tun_no_admin" : "tun_dep_missing",
              reason: !env.admin
                ? "TUN 需要管理员权限，当前是普通权限运行"
                : `缺少 TUN 驱动文件：${(env.tunMissing ?? []).join("、") || "未知"}`,
              impact: "无法创建虚拟网卡，TUN 模式启动会失败",
              fix: !env.admin
                ? "点下面的「以管理员重启」，或用系统代理"
                : "重启程序会重新释放驱动；仍有问题请检查数据目录是否可写",
              canContinue: true,
            }}
          />
          {!env.admin && (
            <button className="btn sm" style={{ marginTop: 8 }} onClick={onElevate}>
              以管理员重启
            </button>
          )}
        </>
      )}

      {/* 系统代理被别的程序占用：不允许静默覆盖，必须用户点头 */}
      {net.value === "sysproxy" && env?.foreignProxy && (
        <Panel
          tone="warn"
          title={
            <>
              <StatusDot status="warning" />
              系统代理已被另一个程序接管
            </>
          }
        >
          <Kv k="当前指向" v={<span className="wz-mono">{env.foreignProxy}</span>} />
          <Kv k="本程序端口" v={<span className="wz-mono">{env.oursProxyAddr}</span>} />
          <label className="wz-row" style={{ marginTop: 8, cursor: "pointer" }}>
            <input
              type="checkbox"
              checked={net.force}
              onChange={(e) => dispatch({ type: "NET_FORCE", force: e.target.checked })}
            />
            <span className="wz-hint">
              我知道会覆盖它，仍然让 RoutePilot 接管（退出时程序会尝试还原原设置）
            </span>
          </label>
        </Panel>
      )}

      {env && (
        <div style={{ marginTop: 12 }}>
          <div className="wz-row" style={{ justifyContent: "space-between", marginBottom: 4 }}>
            <span className="wz-label">环境检查结果</span>
            <button className="btn sm" onClick={onRecheck} disabled={checking}>
              重新检查
            </button>
          </div>
          <Kv
            k="内核"
            v={
              <>
                <StatusDot status={env.kernelRunning ? "success" : "idle"} />{" "}
                {env.kernelRunning ? `运行中 ${env.kernelVersion || ""}` : `未运行（${env.kernelState || "未知"}）`}
                <span className="wz-hint"> · 启动配置时会自动拉起</span>
              </>
            }
          />
          <Kv
            k="权限"
            v={
              env.admin ? (
                <>管理员 · TUN 可用</>
              ) : (
                <>普通用户 · 仅系统代理<span className="wz-hint">（TUN 需要管理员）</span></>
              )
            }
          />
          <Kv k="混合端口" v={<span className="wz-mono">127.0.0.1:{env.mixedPort}</span>} />
          <Kv
            k="系统代理"
            v={
              env.systemProxyOn
                ? <span className="wz-mono">{env.systemProxyAddr}</span>
                : "未开启"
            }
          />
          <Kv
            k="订阅"
            v={
              env.subscriptionReady
                ? `${env.nodeCount} 个节点可用`
                : "没有可用节点（可稍后添加）"
            }
          />
        </div>
      )}

      {env && (env.issues ?? []).length > 0 && net.value !== "tun" && (
        <div style={{ marginTop: 10 }}>
          {(env.issues ?? []).map((is) => (
            <IssueBox key={is.code} issue={is} />
          ))}
        </div>
      )}
    </>
  );
}
