// 第二步：代理模式。
//
// 只有两档可选（规则 / 全局）。「全部直连」刻意不放进来：
// 它会让所有流量绕过代理，属于排查工具，放在设置页并带说明。

import type { Dispatch } from "react";

import type { ModeValue, StepSnapshot, WizardAction } from "../model";
import { Panel, StatusDot } from "../parts";

type Props = {
  mode: StepSnapshot["mode"];
  nodeCount: number;
  hasSubscription: boolean;
  dispatch: Dispatch<WizardAction>;
};

const OPTIONS: Array<{
  id: ModeValue;
  title: string;
  desc: string;
  rec?: boolean;
}> = [
  {
    id: "rule",
    title: "规则模式",
    desc: "按订阅里的规则分流：国内网站直连，需要代理的才走节点。绝大多数情况下选这个。",
    rec: true,
  },
  {
    id: "global",
    title: "全局模式",
    desc: "忽略所有规则，全部流量都走当前出口节点。某个站打不开又懒得排查时临时用。",
  },
];

export default function ModeStep({ mode, nodeCount, hasSubscription, dispatch }: Props) {
  const noNodes = !hasSubscription || nodeCount === 0;

  return (
    <>
      <p className="wz-lead">
        决定流量怎么走。这一步只改代理模式，不会改动你的订阅和进程规则。
      </p>

      <div className="wz-options" role="radiogroup" aria-label="代理模式">
        {OPTIONS.map((o) => (
          <button
            key={o.id}
            type="button"
            role="radio"
            aria-checked={mode.value === o.id}
            className={`wz-option ${mode.value === o.id ? "is-on" : ""}`}
            onClick={() => dispatch({ type: "MODE_SET", value: o.id })}
          >
            <span className="wz-radio" aria-hidden="true" />
            <span className="wz-option-main">
              <span className="wz-option-title">
                {o.title}
                {o.rec && <span className="wz-tag wz-tag--rec">推荐</span>}
                {o.id === "global" && noNodes && (
                  <span className="wz-tag wz-tag--warn">暂无节点</span>
                )}
              </span>
              <span className="wz-option-desc">{o.desc}</span>
            </span>
          </button>
        ))}
      </div>

      {mode.value === "global" && noNodes && (
        <Panel
          tone="warn"
          title={
            <>
              <StatusDot status="warning" />
              全局模式当前没有出口节点
            </>
          }
        >
          <div className="wz-hint">
            全局模式会把所有流量都送往主出口，现在还没有节点，接上代理后会打不开网页。
            可以返回第一步添加订阅，或先选「规则模式」。
          </div>
        </Panel>
      )}

      {mode.value === "rule" && noNodes && (
        <Panel tone="warn" title={<><StatusDot status="warning" />还没有节点</>}>
          <div className="wz-hint">
            规则模式已选好，但没有节点时仍然无法访问外网。可以稍后在「节点」页添加订阅。
          </div>
        </Panel>
      )}
    </>
  );
}
