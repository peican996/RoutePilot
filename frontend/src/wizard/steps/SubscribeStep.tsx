// 第一步：添加订阅。
//
// 关键约束：这里显示的节点数、流量、到期时间全部来自后端的真实拉取结果
// （WizardCheckSubscription 内部走 subscription.Fetch），
// 没有任何本地估算或占位数字。

import type { Dispatch } from "react";

import type { StepSnapshot, WizardAction } from "../model";
import { fmtBytes, fmtExpire } from "../model";
import { Busy, IssueBox, Kv, Panel, StatusDot } from "../parts";

type Props = {
  sub: StepSnapshot["subscribe"];
  dispatch: Dispatch<WizardAction>;
  onCheck: () => void;
  onSkipSub: () => void;
};

export default function SubscribeStep({ sub, dispatch, onCheck, onSkipSub }: Props) {
  const checking = sub.status === "checking";
  const check = sub.check;

  return (
    <>
      <p className="wz-lead">
        订阅里包含了你所有的节点和分流规则。粘贴机场或自建面板提供的
        <strong> 订阅链接 </strong>（通常是 <code className="wz-mono">https://…/api/v1/client/subscribe?token=…</code>），
        程序会立即下载并检查是否真的可用。
      </p>

      <div className="wz-field">
        <label className="wz-label" htmlFor="wz-sub-url">
          订阅地址
        </label>
        <div className="wz-row">
          <input
            id="wz-sub-url"
            className="input"
            style={{ flex: 1, minWidth: 0 }}
            placeholder="https://example.com/api/v1/client/subscribe?token=…"
            value={sub.url}
            spellCheck={false}
            autoComplete="off"
            onChange={(e) => dispatch({ type: "SUB_URL", url: e.target.value })}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !checking && sub.url.trim()) onCheck();
            }}
            disabled={checking}
          />
          <button
            className="btn sm"
            onClick={onCheck}
            disabled={checking || sub.url.trim() === ""}
            title="真实下载一次订阅，确认能解析出节点"
          >
            {checking ? "验证中…" : "验证"}
          </button>
        </div>
        <div className="wz-hint">
          链接里带 token，属于凭据。程序不会把它写进日志，也不会在向导里回显完整地址。
        </div>
      </div>

      {checking && (
        <Panel tone="ok" title={<Busy text="正在连接订阅服务器并解析内容…" />}>
          <div className="wz-hint">大机场订阅可能有几 MB，通常 1-5 秒完成。</div>
        </Panel>
      )}

      {!checking && sub.status === "cancelled" && (
        <Panel tone="warn" title="已取消本次验证">
          <div className="wz-hint">可以重新点「验证」，或直接进入下一步稍后再配。</div>
        </Panel>
      )}

      {!checking && sub.error && (
        <IssueBox
          tone="err"
          issue={{
            code: "sub_check_error",
            reason: sub.error,
            impact: "订阅暂时不可用",
            fix: "检查网络后重试；如果地址来自剪贴板，注意不要带多余空格",
            canContinue: true,
          }}
        />
      )}

      {!checking && check && check.ok && (
        <Panel
          tone="ok"
          title={
            <>
              <StatusDot status="success" />
              {check.existing ? "这个订阅已经添加过了" : "订阅可用"}
            </>
          }
        >
          <Kv k="订阅名" v={check.name || "未命名"} />
          <Kv
            k="节点"
            v={
              <>
                <strong>{check.nodes}</strong> 个节点
                {check.groups > 0 && <> · {check.groups} 个策略组</>}
                {check.rules > 0 && <> · {check.rules} 条规则</>}
              </>
            }
          />
          {check.total > 0 && (
            <Kv
              k="流量"
              v={`已用 ${fmtBytes(check.upload + check.download)} / ${fmtBytes(check.total)}`}
            />
          )}
          <Kv k="到期" v={fmtExpire(check.expire)} />
          <Kv k="耗时" v={`${check.elapsedMs} ms`} />
          {check.existing && (
            <div className="wz-hint" style={{ marginTop: 6 }}>
              沿用已有配置，不会重复下载，也不会覆盖你现有的规则。
            </div>
          )}
        </Panel>
      )}

      {!checking && check && !check.ok && check.issue && (
        <>
          <IssueBox issue={check.issue} tone="err" />
          {check.suggestInsecure && (
            <label className="wz-row" style={{ marginTop: 8, cursor: "pointer" }}>
              <input
                type="checkbox"
                checked={sub.insecure}
                onChange={(e) => dispatch({ type: "SUB_INSECURE", insecure: e.target.checked })}
              />
              <span className="wz-hint">
                这是我自己搭建的面板，允许忽略证书校验后重新验证（公共机场不要勾选）
              </span>
            </label>
          )}
          {check.suggestInsecure && sub.insecure && (
            <button className="btn sm" style={{ marginTop: 8 }} onClick={onCheck}>
              用「忽略证书校验」重新验证
            </button>
          )}
        </>
      )}

      <div className="wz-row wz-row--wrap" style={{ marginTop: 16 }}>
        <button
          className="btn sm"
          onClick={onSkipSub}
          disabled={checking}
          title="没有订阅也能继续，只是暂时没有节点可用"
        >
          我还没有订阅，先跳过
        </button>
        {sub.force && (
          <span className="wz-hint">
            已选择跳过：继续后需要回到「节点」页添加订阅才能上网
          </span>
        )}
      </div>
    </>
  );
}
