// Run with the isolated browser fixture after assigning only current weather
// to Planner in Learn. The test only reads public weather.
import assert from "node:assert/strict";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
export async function permissionReview(page, api, project, agent, executions, restart) {
  const sys = "/projects/" + project + "/system";
  async function until(label, fn) {
    for (let i = 0; i < 180; i++) {
      if (await fn()) return;
      await delay(500);
    }
    throw Error("Timeout: " + label);
  }
  const conv = (await api(sys + "/conversations?agent_id=" + agent, { action: "create", title: "Permission test" }))
    .conversation;
  const url = "/conversations?project=" + project + "&agent=" + agent + "&conversation=" + encodeURIComponent(conv);
  const button = (name) => page.getByRole("button", { name, exact: true });
  const request = async () => (await api(sys + "/requests")).requests?.find((x) => x.approval);
  async function send(city) {
    await page.goto(url);
    const input = page.getByRole("textbox", { name: "Message Planner", exact: true });
    await input.fill(
      "Check the current weather in " +
        city +
        " now using OpenMeteo. Make one fresh lookup and give me the temperature.",
    );
    await input.press("Enter");
  }
  const decisions = async () => (await api(sys + "/approvals")).approvals;
  const start = executions();
  if (process.env.PREVIOUS_SERVER_BIN) {
    await send("Berlin, Germany");
    await until("legacy request", request);
    const held = await request();
    assert.ok(held.approval.rememberable && !held.approval.allow_any_arguments);
    assert.equal(executions(), start);
    await restart();
    const state = async () => (await api("/agents?project_id=" + project)).find((x) => x.id === agent).status;
    if ((await state()) === "stopped") await api("/agents/" + agent + "/start", {});
    await until("server upgrade", async () => (await state()) === "running");
    const fresh = await request();
    assert.equal(fresh.id, held.id);
    assert.equal(fresh.approval.allow_any_arguments, true);
    console.log("PASS legacy request refreshed after upgrade");
    await page.goto(url);
    await button("Approve & remember").click();
    await page
      .getByText(/Any arguments/)
      .first()
      .waitFor();
    assert.equal(executions(), start);
    const applied = page.waitForResponse((r) => r.url().endsWith("/system/apply"));
    await button("Always for this project").click();
    assert.ok((await applied).ok());
    await until("Berlin tool call", () => executions() === start + 1);
    const calls = page
      .locator("details")
      .filter({ has: page.locator("code").filter({ hasText: "get_current_weather" }) });
    const temperature = page.getByText(/°[CF]/);
    await calls.first().waitFor({ timeout: 30000 });
    console.log("Berlin activity visible before answer", (await temperature.count()) === 0);
    await temperature.first().waitFor({ timeout: 60000 });
    assert.equal(await calls.count(), 1);
    await calls.first().locator("summary").click();
    await calls.first().locator("time").waitFor();
    if (process.env.SHOTS) await page.screenshot({ path: join(process.env.SHOTS, "berlin.png") });
    const saved = (await api(sys + "/approvals")).approvals[0].saved_permission;
    assert.equal(saved.scope, "project");
    assert.equal(saved.any_arguments, true);
    console.log("PASS Berlin execution, expandable tool and saved permission");
    await send("Barcelona, Spain");
    await until("Barcelona without another decision", async () => {
      assert.equal(await request(), undefined);
      return executions() === start + 2;
    });
    await calls.nth(1).waitFor({ timeout: 30000 });
    console.log("Barcelona activity visible before answer", (await temperature.count()) === 1);
    await temperature.nth(1).waitFor({ timeout: 60000 });
    assert.equal(await calls.count(), 2);
    assert.equal(executions(), start + 2);
    assert.equal((await api(sys + "/approvals")).approvals.length, 1);
    console.log("PASS two executions, one decision");
    return;
  }
  if (process.env.REVIEWER) {
    const advisory = process.env.REVIEWER === "advice";
    const auditor = await api("/agents", {
      name: "Auditor",
      project_id: project,
      directive:
        "Review only the assigned approval request. Approve a current weather read once through system_review. Escalate everything else. Do not use any other tool.",
      mode: "autonomous",
      start: true,
      include_channels: false,
      bound_app_install_ids: [],
    });
    const snap = await api(sys);
    const reviewer = Object.keys(snap.agent_ids).find((k) => snap.agent_ids[k] === auditor.id);
    assert.ok(reviewer);
    const connection_id = (await api("/mcp-servers?project_id=" + project)).find(
      (m) => m.connection_id > 0,
    ).connection_id;
    const input = {
      base: snap.revision,
      access: [
        {
          agent_id: agent,
          connection_id,
          review: { mode: "learn", reviewer, advisory, review_tool: "get_current_weather" },
        },
      ],
    };
    const plan = await api(sys + "/diff", input);
    await api(sys + "/apply", { ...input, plan: plan.plan });
    await send("Paris, France");
    await until("reviewer", async () => (await api(sys + "/approvals")).approvals?.length);
    console.log("Review requested", (await request())?.approval?.review_agent);
    if (advisory) {
      await until("advice", async () => (await request())?.approval?.recommendation);
      assert.equal(executions(), start);
      await page.goto("/inbox?project=" + project);
      await page.getByRole("button", { name: /Approval.*Review/i }).click();
      await page
        .getByText(/auditor · approve/)
        .first()
        .waitFor();
      await button("Approve").click();
      console.log("PASS recommendation waited for a human");
    }
    await until("reviewed and executed", () => executions() === start + 1);
    const [decision] = (await api(sys + "/approvals")).approvals;
    assert.equal(decision.status, "approved");
    if (!advisory) assert.ok(decision.note.includes(reviewer));
    assert.equal(await request(), undefined);
    console.log("PASS agent review with one real lookup");
    return;
  }
  await send("Paris, France");
  await until("first request", request);
  const held = await request();
  assert.equal(held.approval.rememberable, true);
  assert.equal(executions(), start);
  console.log("PASS first lookup held");
  await page.goto("/inbox?project=" + project);
  await page.setViewportSize({ width: 375, height: 760 });
  await page.getByRole("button", { name: /Approval.*Review/i }).click();
  assert.equal(held.approval.allow_any_arguments, true);
  if (process.env.SHOTS) await page.screenshot({ path: join(process.env.SHOTS, "approval.png") });
  await button("Approve & remember").click();
  if (process.env.SHOTS) await page.screenshot({ path: join(process.env.SHOTS, "options.png") });
  await button("This conversation").waitFor();
  assert.equal(executions(), start);
  assert.ok(await page.locator("[data-inbox-dialog]").evaluate((el) => el.scrollWidth <= el.clientWidth + 1));
  const applied = page.waitForResponse((r) => r.url().endsWith("/system/apply"));
  await button("This conversation").click();
  assert.ok((await applied).ok());
  await until("one execution", () => executions() === start + 1);
  assert.equal(await request(), undefined);
  const snapshot = await api(sys);
  const review = Object.values(snapshot.definition.agents.planner.permissions)[0].review;
  assert.equal(review.remembered.length, 1);
  assert.equal(review.remembered[0].thread, held.approval.thread_scope);
  assert.ok(!review.remembered[0].arguments);
  const original = async () => (await decisions()).find((x) => x.id === held.id);
  const checkUsage = async (count) => {
    const row = await original();
    assert.equal(row.remembered_calls, count);
    assert.ok(row.last_remembered_at);
    assert.ok(!row.used_at);
  };
  assert.equal((await original()).saved_permission.scope, "conversation");
  await checkUsage(1);
  const conflict = await page.request.post("/api" + sys + "/requests", {
    data: { id: held.id, decision: "reject" },
  });
  assert.equal(conflict.status(), 409);
  console.log("PASS mobile remember, one execution, conflicting decision rejected");
  await page.setViewportSize({ width: 1280, height: 840 });
  await page.goto(url);
  const reading = () => page.getByText(/°[CF]/).last().waitFor({ timeout: 60000 });
  await reading();
  for (const action of ["stop", "start"]) {
    await api("/agents/" + agent + "/" + action, {});
    await until(
      action,
      async () =>
        (await api("/agents?project_id=" + project)).find((x) => x.id === agent).status ===
        (action === "start" ? "running" : "stopped"),
    );
  }
  await send("Madrid, Spain");
  await until("remembered lookup", () => executions() === start + 2);
  assert.equal(await request(), undefined);
  await checkUsage(2);
  console.log("PASS remembered lookup after restart");
  const other = (await api(sys + "/conversations?agent_id=" + agent, { action: "create", title: "Separate chat" }))
    .conversation;
  await page.goto(url.replace(encodeURIComponent(conv), encodeURIComponent(other)));
  const input = page.getByRole("textbox", { name: "Message Planner", exact: true });
  await input.fill("Check the current weather in Berlin, Germany now. Use OpenMeteo for a fresh reading.");
  await input.press("Enter");
  await until("separate conversation", request);
  assert.equal(executions(), start + 2);
  await button("Reject").click();
  await until("rejected in separate conversation", async () => !(await request()));
  console.log("PASS cross-conversation isolation");
  await restart();
  const state = async () => (await api("/agents?project_id=" + project)).find((x) => x.id === agent).status;
  if ((await state()) === "stopped") await api("/agents/" + agent + "/start", {});
  await until("server restart", async () => (await state()) === "running");
  await send("Lisbon, Portugal");
  await until("remembered after server restart", () => executions() === start + 3);
  assert.equal(await request(), undefined);
  await checkUsage(3);
  console.log("PASS saved scope survived a server restart");
  await page.goto(url);
  await button("Undo").waitFor();
  const saved = page.waitForResponse((r) => r.url().endsWith("/system/apply"));
  await button("Undo").click();
  assert.ok((await saved).ok());
  assert.equal(
    Object.values((await api(sys)).definition.agents.planner.permissions)[0].review.remembered?.length ?? 0,
    0,
  );
  assert.ok(!(await original()).saved_permission);
  await checkUsage(3);
  console.log("PASS revoked from Chat");
  await send("Rome, Italy");
  await until("revoked", request);
  assert.equal(executions(), start + 3);
  await button("Reject").click();
  await until("rejected", async () => !(await request()));
  assert.equal(executions(), start + 3);
  console.log("PASS revocation and rejection");
  await send("Stockholm, Sweden");
  await until("time-limited request", request);
  const expires = Date.now() + 3600000;
  await button("Approve & remember").click();
  const limited = page.waitForResponse((r) => r.url().endsWith("/system/apply"));
  await button("For 1 hour").click();
  assert.ok((await limited).ok());
  await until("time-limited execution", () => executions() === start + 4);
  const grant = (await api(sys + "/approvals")).approvals[0].saved_permission;
  assert.equal(grant.scope, "until");
  assert.equal(grant.any_arguments, true);
  assert.ok(Math.abs(Date.parse(grant.expires) - expires) < 30000);
  await page.goto(url.replace(encodeURIComponent(conv), encodeURIComponent(other)));
  await input.fill("Check the current weather in Vienna, Austria now. Use OpenMeteo for a fresh reading.");
  await input.press("Enter");
  await until("other chat with time limit", () => executions() === start + 5);
  await reading();
  assert.equal(await request(), undefined);
  assert.equal(executions(), start + 5);
  console.log("PASS one-hour permission works across chats");

  // A second human request with identical text is distinct from an automatic
  // retry. Test in one conversation and wait for each specific reply.
  const connection_id = (await api("/mcp-servers?project_id=" + project)).find((m) => m.connection_id > 0).connection_id;
  async function setConditions(conditions) {
    const input = {
      base: (await api(sys)).revision,
      access: [{ agent_id: agent, connection_id, review: { mode: "cautious", conditions } }],
    };
    const plan = await api(sys + "/diff", input);
    assert.ok(plan.can_apply);
    await api(sys + "/apply", { ...input, plan: plan.plan });
  }
  await setConditions([{ tool: "get_current_weather", argument: "timezone", value: '"Europe/Paris"', effect: "ask" }]);
  const prompt = "Use get_current_weather for Paris, France. Explicitly set the timezone argument to Europe/Paris. Give me the current temperature.";
  const history = async () =>
    (await api(sys + "/interactions?mine=1&agent_id=" + agent + "&conversation=" + encodeURIComponent(other))).interactions;
  async function ask() {
    const seen = new Set((await history()).map((x) => x.id));
    await input.fill(prompt);
    await input.press("Enter");
    let id;
    await until("new user input", async () => {
      id = (await history()).find((x) => x.action === "receive" && x.message === prompt && !seen.has(x.id))?.id;
      return id;
    });
    return () => until("reply", async () => (await history()).some((x) => x.action === "reply" && x.parent_id === id));
  }
  const rejected = await ask();
  await until("timezone review", request);
  const pending = await request();
  assert.equal(pending.approval.arguments.timezone, "Europe/Paris");
  assert.ok(!pending.approval.rememberable);
  await button("Reject").click();
  await rejected();
  const prior = await decisions();
  assert.equal(prior[0].status, "rejected");
  assert.equal(executions(), start + 5);
  await setConditions([]);
  assert.equal(executions(), start + 5);
  const fresh = await ask();
  await fresh();
  assert.equal(executions(), start + 6);
  assert.equal((await decisions()).length, prior.length);
  assert.equal((await decisions())[0].status, "rejected");
  console.log("PASS identical new request after rejection follows current read policy");
}
