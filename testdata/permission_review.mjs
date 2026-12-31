// Run with the isolated browser fixture after assigning only current weather
// to Planner in Learn. The test only reads public weather.
import assert from "node:assert/strict";
import { setTimeout as delay } from "node:timers/promises";
export async function permissionReview(page, api, project, agent, executions) {
  const sys = "/projects/" + project + "/system";
  async function until(label, fn) {
    for (let i = 0; i < 180; i++) {
      if (await fn()) return;
      await delay(500);
    }
    throw Error("Timeout: " + label);
  }
  const conv = (
    await api(sys + "/conversations?agent_id=" + agent, { action: "create", title: "Permission test" })
  ).conversation;
  const url =
    "/conversations?project=" + project + "&agent=" + agent + "&conversation=" + encodeURIComponent(conv);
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
  const start = executions();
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
      await page.getByText(/auditor · approve/).first().waitFor();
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
  await page.getByText("Remember this permission", { exact: true }).click();
  await page.getByLabel("Duration").selectOption("project");
  await page.getByLabel("Include other arguments for this tool").check();
  const diff = page.waitForResponse((r) => r.url().endsWith("/system/diff"));
  await button("Review future access").click();
  const planInfo = await (await diff).json();
  console.log(
    "Review",
    planInfo.can_apply,
    planInfo.changes?.map((c) => [c.target, c.fields]),
  );
  await button("Approve and remember").waitFor();
  assert.equal(executions(), start);
  assert.ok(await page.locator("[data-inbox-dialog]").evaluate((el) => el.scrollWidth <= el.clientWidth + 1));
  const applied = page.waitForResponse((r) => r.url().endsWith("/system/apply"));
  await button("Approve and remember").click();
  assert.ok((await applied).ok());
  await until("one execution", () => executions() === start + 1);
  assert.equal(await request(), undefined);
  const snapshot = await api(sys);
  const review = Object.values(snapshot.definition.agents.planner.permissions)[0].review;
  assert.equal(review.remembered.length, 1);
  const conflict = await page.request.post("/api" + sys + "/requests", {
    data: { id: held.id, decision: "reject" },
  });
  assert.equal(conflict.status(), 409);
  console.log("PASS mobile remember, one execution, conflicting decision rejected");
  await page.setViewportSize({ width: 1280, height: 840 });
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
  console.log("PASS remembered lookup after restart");
  await page.goto("/agents/" + agent + "?project=" + project);
  await button("Capabilities").click();
  await button("Permissions").click();
  await page.getByRole("button", { name: /1 saved.*Manage/ }).click();
  await button("Revoke").click();
  await button("Review access").click();
  const saved = page.waitForResponse((r) => r.url().endsWith("/system/apply"));
  await button("Apply access").click();
  assert.ok((await saved).ok());
  console.log("PASS revoked from Planner permissions");
  await page.goto("/inbox?project=" + project);
  await send("Rome, Italy");
  await until("revoked", request);
  assert.equal(executions(), start + 2);
  await button("Reject").click();
  await until("rejected", async () => !(await request()));
  assert.equal(executions(), start + 2);
  console.log("PASS revocation and rejection");
}
