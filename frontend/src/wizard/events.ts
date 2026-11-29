// 向导与外部页面之间唯一的耦合点。
// 设置页只需要知道"唤起向导"这件事，不需要 import 组件本身
// （否则会把向导的 CSS 一并拖进设置页的依赖图）。

export const OPEN_WIZARD_EVENT = "routepilot:open-wizard";

/** 唤起首次配置向导（设置页「重新运行配置向导」用）。 */
export function requestOpenWizard(): void {
  window.dispatchEvent(new Event(OPEN_WIZARD_EVENT));
}
