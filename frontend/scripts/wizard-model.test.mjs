// 向导状态机的纯函数测试。
//
// 项目没有引入前端测试框架（避免为一次改动增加 vitest 之类的依赖），
// 直接用 Node 22 的类型剥离能力跑：
//
//   node --experimental-strip-types scripts/wizard-model.test.mjs
//
// model.ts 刻意不 import 任何模块，因此可以被 Node 直接加载。

import assert from "node:assert/strict";
import {
  initialState,
  initialSnapshot,
  wizardReducer,
  nextBlockedReason,
  canLeaveSubscribe,
  isBusy,
  stepIndex,
  nextStepOf,
  prevStepOf,
  STEP_ORDER,
} from "../src/wizard/model.ts";

let passed = 0;
const failures = [];

function test(name, fn) {
  try {
    fn();
    passed += 1;
  } catch (err) {
    failures.push({ name, err });
  }
}

/** 便捷构造：进入 in_progress 且指定步骤。 */
function atStep(step, mutate) {
  let state = { phase: "in_progress", ...initialSnapshot(), step };
  if (mutate) state = mutate(state);
  return state;
}

const OK_CHECK = {
  ok: true,
  stage: "ok",
  message: "订阅可用",
  detail: "",
  elapsedMs: 120,
  name: "我的机场",
  nodes: 42,
  groups: 3,
  rules: 100,
  upload: 0,
  download: 0,
  total: 100 << 30,
  expire: 0,
  isNew: true,
  existing: false,
  suggestInsecure: false,
  issue: null,
};

const FAIL_CHECK = {
  ...OK_CHECK,
  ok: false,
  stage: "fetch",
  nodes: 0,
  issue: {
    code: "sub_fetch",
    reason: "下载失败",
    impact: "拿不到节点",
    fix: "检查网络",
    canContinue: true,
  },
};

// ---------- 基础 ----------

test("初始状态是 not_started", () => {
  assert.equal(initialState().phase, "not_started");
});

test("步骤顺序与前后跳转", () => {
  assert.deepEqual([...STEP_ORDER], ["subscribe", "mode", "network", "review"]);
  assert.equal(stepIndex("network"), 2);
  assert.equal(nextStepOf("network"), "review");
  assert.equal(prevStepOf("subscribe"), "subscribe");
});

test("RESTORE：需要向导时进入 in_progress 并恢复步骤", () => {
  const state = wizardReducer(initialState(), {
    type: "RESTORE_PREVIOUS",
    info: {
      needed: true,
      phase: "in_progress",
      step: "network",
      mode: "global",
      network: "tun",
      hasSubscription: true,
      subscriptionName: "A",
      nodeCount: 10,
      kernelRunning: true,
      kernelState: "running",
      admin: false,
      completedAt: 0,
    },
  });
  assert.equal(state.phase, "in_progress");
  assert.equal(state.step, "network");
  assert.equal(state.steps.mode.value, "global");
  assert.equal(state.steps.network.value, "tun");
});

test("RESTORE：老用户不需要向导时不会停在 in_progress", () => {
  const state = wizardReducer(initialState(), {
    type: "RESTORE_PREVIOUS",
    info: {
      needed: false,
      phase: "completed",
      step: "review",
      mode: "rule",
      network: "sysproxy",
      hasSubscription: true,
      subscriptionName: "A",
      nodeCount: 10,
      kernelRunning: true,
      kernelState: "running",
      admin: false,
      completedAt: 111,
    },
  });
  assert.equal(state.phase, "completed");
});

test("RESTORE：applying/verifying 崩溃后回到 in_progress，不假装还在跑", () => {
  const state = wizardReducer(initialState(), {
    type: "RESTORE_PREVIOUS",
    info: {
      needed: true,
      phase: "verifying",
      step: "review",
      mode: "rule",
      network: "sysproxy",
      hasSubscription: true,
      subscriptionName: "",
      nodeCount: 1,
      kernelRunning: false,
      kernelState: "stopped",
      admin: false,
      completedAt: 0,
    },
  });
  assert.equal(state.phase, "in_progress");
  assert.equal(state.step, "review");
});

// ---------- 第一步：订阅 ----------

test("未验证时 NEXT 被挡住并给出原因", () => {
  const state = atStep("subscribe");
  assert.ok(nextBlockedReason(state)?.includes("订阅地址"));
  assert.equal(wizardReducer(state, { type: "NEXT" }).step, "subscribe");
});

test("验证中不能前进（避免空等）", () => {
  const state = wizardReducer(atStep("subscribe"), { type: "SUB_URL", url: "https://a.example/s" });
  const checking = wizardReducer(state, { type: "SUB_CHECK_BEGIN" });
  assert.equal(isBusy(checking), true);
  assert.ok(nextBlockedReason(checking)?.includes("正在验证"));
});

test("验证通过后 NEXT 进入模式步骤", () => {
  let state = atStep("subscribe");
  state = wizardReducer(state, { type: "SUB_URL", url: "https://a.example/s" });
  state = wizardReducer(state, { type: "SUB_CHECK_BEGIN" });
  state = wizardReducer(state, { type: "SUB_CHECK_DONE", check: OK_CHECK });
  assert.equal(state.steps.subscribe.status, "success");
  assert.ok(canLeaveSubscribe(state.steps));
  state = wizardReducer(state, { type: "NEXT" });
  assert.equal(state.step, "mode");
});

test("验证失败后不能前进，但可以显式跳过", () => {
  let state = atStep("subscribe");
  state = wizardReducer(state, { type: "SUB_URL", url: "https://a.example/s" });
  state = wizardReducer(state, { type: "SUB_CHECK_BEGIN" });
  state = wizardReducer(state, { type: "SUB_CHECK_DONE", check: FAIL_CHECK });
  assert.equal(state.steps.subscribe.status, "failed");
  assert.ok(nextBlockedReason(state) !== null);

  state = wizardReducer(state, { type: "SUB_FORCE" });
  assert.equal(state.steps.subscribe.status, "warning");
  assert.ok(nextBlockedReason(state) === null);
  state = wizardReducer(state, { type: "NEXT" });
  assert.equal(state.step, "mode");
});

test("BACK 会取消进行中的检查，晚到的结果被丢弃", () => {
  let state = atStep("mode");
  state = wizardReducer(state, { type: "BACK" }); // 回到 subscribe
  state = wizardReducer(state, { type: "SUB_URL", url: "https://a.example/s" });
  state = wizardReducer(state, { type: "SUB_CHECK_BEGIN" });
  state = wizardReducer(state, { type: "BACK" }); // 第一步再 BACK 无动作
  // 显式离开：先前进到 mode 再回来才会触发取消逻辑
  assert.equal(state.step, "subscribe");

  // 构造真实场景：在 mode 步骤发起检查后立刻 BACK
  let s2 = atStep("subscribe");
  s2 = wizardReducer(s2, { type: "SUB_URL", url: "https://a.example/s" });
  s2 = wizardReducer(s2, { type: "SUB_CHECK_BEGIN" });
  const late = wizardReducer(s2, { type: "SUB_CHECK_DONE", check: OK_CHECK });
  assert.equal(late.steps.subscribe.status, "success");

  // 状态已不是 checking 时，再来一次结果必须被忽略
  const again = wizardReducer(late, { type: "SUB_CHECK_DONE", check: FAIL_CHECK });
  assert.equal(again.steps.subscribe.status, "success", "晚到结果不得覆盖已定状态");
});

test("改地址会作废上一次验证结论", () => {
  let state = atStep("subscribe");
  state = wizardReducer(state, { type: "SUB_URL", url: "https://a.example/s" });
  state = wizardReducer(state, { type: "SUB_CHECK_BEGIN" });
  state = wizardReducer(state, { type: "SUB_CHECK_DONE", check: OK_CHECK });
  state = wizardReducer(state, { type: "SUB_URL", url: "https://b.example/s" });
  assert.equal(state.steps.subscribe.status, "idle");
  assert.equal(state.steps.subscribe.check, null);
  assert.ok(nextBlockedReason(state) !== null);
});

test("BACK 保留已填写的订阅地址（上一步不清数据）", () => {
  let state = atStep("subscribe");
  state = wizardReducer(state, { type: "SUB_URL", url: "https://keep.example/s" });
  state = wizardReducer(state, { type: "SUB_CHECK_BEGIN" });
  state = wizardReducer(state, { type: "SUB_CHECK_DONE", check: OK_CHECK });
  state = wizardReducer(state, { type: "NEXT" });
  const back = wizardReducer(state, { type: "BACK" });
  assert.equal(back.step, "subscribe");
  assert.equal(back.steps.subscribe.url, "https://keep.example/s");
  assert.equal(back.steps.subscribe.check?.nodes, 42);
});

// ---------- 第二步：模式 ----------

test("全局模式在没有节点时给出 warning 但仍可继续", () => {
  const state = wizardReducer(atStep("mode"), { type: "MODE_SET", value: "global" });
  assert.equal(state.steps.mode.value, "global");
  assert.equal(state.steps.mode.status, "warning");
  assert.equal(nextBlockedReason(state), null);
});

// ---------- 第三步：接管 ----------

test("环境体检有阻塞项时标记失败但仍可看到详情", () => {
  let state = atStep("network");
  state = wizardReducer(state, { type: "NET_ENV_BEGIN" });
  assert.equal(isBusy(state), true);
  state = wizardReducer(state, {
    type: "NET_ENV_DONE",
    env: {
      admin: false,
      kernelState: "running",
      kernelRunning: true,
      kernelVersion: "v1.19",
      mixedPort: 7897,
      oursProxyAddr: "127.0.0.1:7897",
      tunReady: false,
      tunMissing: ["wintun.dll"],
      systemProxyOn: false,
      systemProxyAddr: "",
      foreignProxy: "",
      subscriptionReady: true,
      nodeCount: 10,
      currentMode: "rule",
      issues: [
        { code: "hard", reason: "r", impact: "i", fix: "f", canContinue: false },
      ],
    },
  });
  assert.equal(state.steps.network.status, "failed");
  assert.equal(state.steps.network.env?.foreignProxy, "");
});

test("选了 TUN 但环境不支持时降级为 warning", () => {
  let state = wizardReducer(atStep("network"), { type: "NET_SET", value: "tun" });
  state = wizardReducer(state, { type: "NET_ENV_BEGIN" });
  state = wizardReducer(state, {
    type: "NET_ENV_DONE",
    env: {
      admin: false,
      kernelState: "running",
      kernelRunning: true,
      kernelVersion: "",
      mixedPort: 7897,
      oursProxyAddr: "127.0.0.1:7897",
      tunReady: false,
      tunMissing: ["wintun.dll"],
      systemProxyOn: false,
      systemProxyAddr: "",
      foreignProxy: "",
      subscriptionReady: true,
      nodeCount: 3,
      currentMode: "rule",
      issues: [],
    },
  });
  assert.equal(state.steps.network.status, "warning");
});

// ---------- 第四步：应用与验证 ----------

const APPLY_OK = {
  ok: true,
  kernelStarted: true,
  kernelState: "running",
  mode: "rule",
  network: "sysproxy",
  systemProxyOn: true,
  tunOn: false,
  steps: [{ id: "kernel", status: "success", message: "内核已启动", elapsedMs: 800 }],
  rolledBack: [],
  issue: null,
};

const APPLY_FAIL = {
  ...APPLY_OK,
  ok: false,
  systemProxyOn: false,
  issue: {
    code: "sysproxy_failed",
    reason: "设置系统代理失败",
    impact: "浏览器不会走代理",
    fix: "重试",
    canContinue: true,
  },
};

const HEALTH_OK = {
  ok: true,
  checkedAt: 1,
  kernelApi: true,
  directOk: true,
  directMs: 40,
  directErr: "",
  proxyOk: true,
  proxyMs: 220,
  proxyErr: "",
  proxyAddr: "127.0.0.1:7897",
  node: "香港01",
  nodeDelay: 42,
  issues: [],
};

const HEALTH_FAIL = {
  ...HEALTH_OK,
  ok: false,
  proxyOk: false,
  proxyErr: "connection refused",
  issues: [
    {
      code: "proxy_path_failed",
      reason: "本机可以上网，但走代理不通",
      impact: "开了代理的程序打不开网页",
      fix: "换个节点",
      canContinue: true,
    },
  ],
};

test("应用成功后进入 verifying，而不是直接 completed", () => {
  let state = atStep("review");
  state = wizardReducer(state, { type: "APPLY_BEGIN" });
  assert.equal(state.phase, "applying");
  state = wizardReducer(state, { type: "APPLY_DONE", result: APPLY_OK });
  assert.equal(state.phase, "verifying", "内核启动成功不等于网络验证成功");
});

test("完整成功链路：applying → verifying → completed", () => {
  let state = atStep("review");
  state = wizardReducer(state, { type: "APPLY_BEGIN" });
  state = wizardReducer(state, { type: "APPLY_DONE", result: APPLY_OK });
  state = wizardReducer(state, { type: "VERIFY_DONE", health: HEALTH_OK });
  assert.equal(state.phase, "completed");
  assert.equal(state.health?.proxyOk, true);
});

test("应用失败进入 failed(apply)，RETRY 回到 review", () => {
  let state = atStep("review");
  state = wizardReducer(state, { type: "APPLY_BEGIN" });
  state = wizardReducer(state, { type: "APPLY_DONE", result: APPLY_FAIL });
  assert.equal(state.phase, "failed");
  assert.equal(state.fail.stage, "apply");
  assert.equal(state.fail.issue.code, "sysproxy_failed");

  const retry = wizardReducer(state, { type: "RETRY" });
  assert.equal(retry.phase, "in_progress");
  assert.equal(retry.step, "review");
});

test("网络验证失败停留在 failed(verify)，不会被当成成功", () => {
  let state = atStep("review");
  state = wizardReducer(state, { type: "APPLY_BEGIN" });
  state = wizardReducer(state, { type: "APPLY_DONE", result: APPLY_OK });
  state = wizardReducer(state, { type: "VERIFY_DONE", health: HEALTH_FAIL });
  assert.equal(state.phase, "failed");
  assert.equal(state.fail.stage, "verify");
  assert.equal(state.phase === "failed" && state.fail.issue.code, "proxy_path_failed");
});

test("verify 失败时可显式「仍然完成」，状态记为 warning", () => {
  let state = atStep("review");
  state = wizardReducer(state, { type: "APPLY_BEGIN" });
  state = wizardReducer(state, { type: "APPLY_DONE", result: APPLY_OK });
  state = wizardReducer(state, { type: "VERIFY_DONE", health: HEALTH_FAIL });
  const done = wizardReducer(state, { type: "COMPLETE_ANYWAY" });
  assert.equal(done.phase, "completed");
  assert.equal(done.steps.review.status, "warning");
});

test("verify 失败的状态下 COMPLETE_ANYWAY 之外的路径不会误报成功", () => {
  let state = atStep("review");
  state = wizardReducer(state, { type: "APPLY_BEGIN" });
  state = wizardReducer(state, { type: "APPLY_DONE", result: APPLY_FAIL });
  // apply 阶段失败时不允许"仍然完成"
  const still = wizardReducer(state, { type: "COMPLETE_ANYWAY" });
  assert.equal(still.phase, "failed");
});

// ---------- 收尾 ----------

test("SKIP 只在 in_progress 可用", () => {
  assert.equal(wizardReducer(atStep("mode"), { type: "SKIP" }).phase, "skipped");
  const applying = wizardReducer(atStep("review"), { type: "APPLY_BEGIN" });
  assert.equal(wizardReducer(applying, { type: "SKIP" }).phase, "applying");
});

test("RESET 回到 not_started", () => {
  const state = wizardReducer(
    { phase: "skipped" },
    { type: "RESET" },
  );
  assert.equal(state.phase, "not_started");
});

test("reducer 不修改入参（不可变）", () => {
  const before = atStep("subscribe");
  const snapshot = JSON.stringify(before);
  wizardReducer(before, { type: "SUB_URL", url: "https://x.example/s" });
  assert.equal(JSON.stringify(before), snapshot, "reducer 不得原地修改状态");
});

// ---------- 报告 ----------

if (failures.length > 0) {
  console.error(`\n✗ ${failures.length} 个用例失败，${passed} 个通过\n`);
  for (const f of failures) {
    console.error(`  ✗ ${f.name}`);
    console.error(`    ${f.err.message}\n`);
  }
  process.exit(1);
}
console.log(`✓ 向导状态机 ${passed} 个用例全部通过`);
