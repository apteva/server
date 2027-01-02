// Tutorial step 14. Run via INTERRUPTIONS=reject or INTERRUPTIONS=approve node native_chat.mjs.
import assert from "node:assert/strict";
import { setTimeout as delay } from "node:timers/promises";

async function until(description, check) {
  const end = Date.now() + 90000;
  while (Date.now() < end) {
    const value = await check();
    if (value) return value;
    await delay(350);
  }
  throw Error("Timed out waiting for " + description);
}

const button = (page, name) => page.getByRole("button", { name, exact: true });
const hidden = { state: "hidden" };
const replies = (list, parent) => list.filter((x) => x.action === "reply" && x.parent_id === parent);

export async function runFlow(page, api, project, agent, approve = false) {
  const system = "/projects/" + project + "/system";
  const conversations = system + "/conversations?agent_id=" + agent;
  const create = async (title) => (await api(conversations, { action: "create", title })).conversation;
  const meeting = await create("Meeting");
  const other = await create("Notes");
  const rows = async (id = meeting) =>
    (await api(system + "/interactions?mine=1&agent_id=" + agent + "&conversation=" + encodeURIComponent(id)))
      .interactions;
  const response = async (id) => until("reply for " + id, async () => replies(await rows(), id)[0]);
  const pending = async () => (await api(system + "/requests")).requests ?? [];
  const pageURL =
    "/conversations?project=" + project + "&agent=" + agent + "&conversation=" + encodeURIComponent(meeting);
  await page.goto(pageURL);
  const goal = page.getByRole("textbox", { name: "Message Planner", exact: true });
  const log = page.getByRole("log", { name: "Recent exchanges" });
  async function send(text) {
    await goal.fill(text);
    const receipt = page.waitForResponse(
      (r) => r.url().includes(system + "/interactions") && r.request().method() === "POST",
    );
    await goal.press("Enter");
    const result = await receipt;
    assert.ok(result.ok(), "message rejected " + result.status());
    const input = await result.json();
    assert.equal(input.conversation, meeting);
    assert.equal(input.message, text);
    return input.id;
  }
  const facts = await send(
    "Our meeting is Tuesday at 10 AM at Cafe Lime with six people. Remember these details for my next questions. Just say OK.",
  );
  await response(facts);
  const ids = [];
  for (const text of ["What time?", "Where?", "How many people?"]) ids.push(await send(text));
  assert.equal(new Set(ids).size, 3);
  await button(page, "Notes").click();
  await page.waitForURL((u) => u.searchParams.get("conversation") === other);
  assert.equal(replies(await rows(), ids[2]).length, 0, "switch happened too late");
  console.log("Three accepted inputs, switched to Notes");
  const message = (id) => log.locator(`[data-message-id="${id}"]`);
  const received = [];
  const checks = [/10/, /Lime/i, /6|six/i];
  for (const [i, id] of ids.entries()) {
    const reply = await response(id);
    assert.match(reply.message, checks[i]);
    assert.equal(reply.conversation, meeting);
    received.push(reply.id);
  }
  assert.equal((await rows(other)).length, 0);
  assert.doesNotMatch(await log.innerText(), /10|Lime|six/i);
  await button(page, "Meeting").click();
  await page.waitForURL((u) => u.searchParams.get("conversation") === meeting);
  const delivered = await rows();
  for (const id of ids) assert.equal(replies(delivered, id).length, 1);
  for (const id of received) await message(id).waitFor();
  console.log("PASS burst and chat switch");
  const context = page.context();
  const review = await context.newPage();
  const widget = await context.newPage();
  const errors = [];
  for (const tab of [review, widget]) {
    tab.setDefaultTimeout(15000);
    tab.on("pageerror", (e) => errors.push(e.message));
  }
  const layout = await page.request.patch("/api/ui-layout/projects/" + project + "/surfaces/dashboard.home", {
    data: { value: [{ id: "inbox", component: "native:inbox", size: "half" }] },
  });
  assert.ok(layout.ok());
  await review.goto("/inbox?project=" + project);
  await widget.goto("/dashboard?project=" + project);
  const question = (tab) => tab.getByRole("button", { name: /Question.*Reply/i });
  const approval = (tab) => tab.getByRole("button", { name: /Approval.*Review/i });
  const bell = page.getByRole("button", { name: /^Notifications/ });
  const tray = page.getByRole("region", { name: "Notifications" });
  const modal = (tab) => tab.locator("[data-inbox-dialog]");
  async function fits(locator) {
    await locator.waitFor();
    await locator.scrollIntoViewIfNeeded();
    assert.ok(
      await locator.evaluate((el) => {
        const box = el.getBoundingClientRect();
        return (
          document.documentElement.scrollWidth <= innerWidth &&
          box.left >= 0 &&
          box.right <= innerWidth + 1 &&
          el.scrollWidth <= el.clientWidth + 1
        );
      }),
      "phone overflow " + locator,
    );
  }
  const draft = await send(
    "Draft an invitation for a separate event. Ask me for the event name in my Inbox first. Use one plain text question.",
  );
  await button(page, "New message").click({ timeout: 90000 });
  const [q] = await pending();
  assert.equal(q.parent_id, draft);
  assert.equal(q.conversation, meeting);
  const unrelated = await send("Unrelated question, what is 23 plus 19? Answer with the number only.");
  assert.match((await response(unrelated)).message, /42/);
  assert.deepEqual(
    (await pending()).map((x) => x.id),
    [q.id],
  );
  assert.equal(replies(await rows(), q.id).length, 0);
  console.log("PASS unrelated message kept the original question pending");
  await question(review).waitFor();
  await question(widget).waitFor();
  const nav = widget.getByRole("navigation", { name: "Main navigation" });
  await nav.getByRole("link", { name: /^Inbox\s*1$/ }).waitFor();
  await review.setViewportSize({ width: 375, height: 720 });
  await question(review).click();
  await fits(review.getByText(q.message, { exact: true }));
  await fits(review.getByLabel("Your answer"));
  await fits(button(review, "Send answer"));
  const state = async () => (await api("/agents?project_id=" + project)).find((x) => x.id === agent).status;
  const before = (await rows()).map((x) => x.id);
  for (const [action, status] of [
    ["stop", "stopped"],
    ["start", "running"],
  ]) {
    await api("/agents/" + agent + "/" + action, {});
    await until(status, async () => (await state()) === status);
  }
  await page.reload();
  // New message moves the old prompt out of the composer. It remains in Inbox.
  await log.getByText("42", { exact: true }).waitFor();
  await question(widget).waitFor();
  assert.deepEqual(
    (await rows()).map((x) => x.id),
    before,
  );
  assert.deepEqual(
    (await pending()).map((x) => x.id),
    [q.id],
  );
  console.log("PASS agent restart preserved history and question");
  await bell.click();
  await question(tray).click();
  await tray.getByLabel("Your answer").fill("Orchid Day");
  await button(tray, "Send answer").click();
  await tray.getByText(q.message, { exact: true }).waitFor(hidden);
  await bell.click();
  for (const tab of [review, widget]) {
    await tab.getByText("You’re all caught up.", { exact: true }).first().waitFor();
    await tab.getByRole("button", { name: "Notifications", exact: true }).waitFor();
    assert.equal(await tab.getByText(q.message, { exact: true }).count(), 0);
  }
  await nav.getByRole("link", { name: "Inbox", exact: true }).waitFor();
  await button(review, "Open").waitFor();
  const completed = await response(draft);
  assert.match(completed.message, /Orchid Day/i);
  const answers = replies(await rows(), q.id);
  assert.equal(answers.length, 1);
  assert.equal(answers[0].conversation, meeting);
  assert.equal(answers[0].message, "Orchid Day");
  await message(answers[0].id).waitFor();
  await message(completed.id).waitFor();
  assert.equal(await message(answers[0].id).count(), 1);
  assert.equal(replies(await rows(), draft).length, 1);
  console.log("PASS one bell answer cleared both tabs and resumed the right chat");
  const lookup = await send("Check the current weather in Paris, France using OpenMeteo now.");
  await approval(review).click({ timeout: 90000 });
  await approval(widget).click();
  const [held] = await pending();
  assert.equal(held.parent_id, lookup);
  assert.equal(held.approval.status, "waiting");
  const phone = modal(review);
  const details = phone.getByText("Details", { exact: true });
  await details.click();
  await fits(phone.locator("pre"));
  for (const name of ["Approve", "Reject"]) {
    const control = button(phone, name);
    await fits(control);
    await control.click({ trial: true });
  }
  assert.equal(held.approval.tool, "get_current_weather");
  const choice = approve ? "approve" : "reject";
  await button(phone, approve ? "Approve" : "Reject").click();
  await phone.waitFor(hidden);
  await modal(widget).waitFor(hidden);
  await approval(widget).waitFor(hidden);
  await button(review, "History").click();
  await review.getByRole("button", { name: approve ? /Approved.*Paris/i : /Rejected.*Paris/i }).waitFor();
  assert.equal(await review.getByRole("button", { name: /^(Approved|Rejected).*Paris/i }).count(), 1);
  const stale = await widget.request.post("/api" + system + "/requests", {
    data: {
      id: held.id,
      decision: approve ? "reject" : "approve",
    },
  });
  assert.equal(stale.status(), 409);
  const decision = replies(await rows(), held.id);
  assert.equal(decision.length, 1);
  assert.equal(decision[0].decision, choice);
  await response(lookup);
  assert.equal((await pending()).length, 0);
  assert.deepEqual(errors, []);
  console.log("PASS phone details, two-tab decision, conflict and History", choice);
}

// Use actual Core tool calls against an approval-gated loopback integration.
export async function setupPlanner(page, api, project) {
  const agent = await api("/agents", {
    name: "Planner",
    project_id: project,
    directive: "Help me plan my day and write messages.",
    mode: "cautious",
    start: true,
    include_channels: false,
    bound_app_install_ids: [],
  });
  await page.goto("/integrations?project=" + project);
  await button(page, "Add integration").click();
  await page.getByLabel("Search integrations", { exact: true }).fill("OpenMeteo");
  await page.getByText("OpenMeteo", { exact: true }).first().click();
  await page.locator("form input[required]").first().fill("OpenMeteo");
  await page.getByRole("checkbox", { name: /Expose tools/ }).check();
  await button(page, "Connect").click();
  await button(page, "Continue to agent access").waitFor();
  for (const input of await page
    .locator("label")
    .filter({ hasText: /get_|search_/ })
    .locator("input[type=checkbox]")
    .all()) {
    await input.uncheck();
  }
  await page.locator("label").filter({ hasText: "get_current_weather" }).getByRole("checkbox").first().check();
  await button(page, "Continue to agent access").click();
  await page.getByRole("checkbox", { name: "Planner" }).check();
  await page.getByLabel("All tools").selectOption({ label: "Ask before every call" });
  await button(page, "Review access").click();
  await button(page, "Apply access").click();
  await page.getByText("Agent access saved.").waitFor({ timeout: 30000 });
  return agent.id;
}

export function scriptedPlanner(api, system) {
  const emitted = new Set();
  return async (user, tools) => {
    if (!tools.includes("apteva-system_system_reply")) return;
    const history = (await api(system + "/interactions")).interactions;
    for (const x of history.slice().reverse()) {
      if (x.action !== "receive" || !user.includes(x.id) || emitted.has(x.id)) continue;
      const call = (name, args) => ({ name, arguments: JSON.stringify(args) });
      const lookup = () =>
        call("openmeteo_get_current_weather", {
          latitude: 48.8566,
          longitude: 2.3522,
          timezone: "Europe/Paris",
          _reason: "Checking weather in Paris",
        });
      const send = (message) => {
        emitted.add(x.id);
        return call("apteva-system_system_reply", { parent_id: x.id, key: "reply" + x.id, message });
      };
      if (x.message.startsWith("Draft an invitation") || x.message.startsWith("Check the current weather")) {
        const question = history.find((row) => row.parent_id === x.id && row.action === "request");
        if (question) {
          const answer = replies(history, question.id)[0];
          if (!answer || !user.includes(answer.id)) continue;
          if (answer.decision === "approve") {
            if (emitted.has(answer.id)) return send("Lookup completed.");
            emitted.add(answer.id);
            return lookup();
          }
          return send(answer.decision ? "Lookup declined." : "Invitation for " + answer.message);
        }
        if (emitted.has("asked-" + x.id)) continue;
        emitted.add("asked-" + x.id);
        if (x.message.startsWith("Draft")) {
          return call("apteva-system_system_request", {
            parent_id: x.id,
            key: "event",
            to: "@owner",
            message: "What should we call the event?",
          });
        }
        return lookup();
      }
      const result = { "What time?": "10 AM", "Where?": "Cafe Lime", "How many people?": "Six people" }[x.message];
      if (result) await delay(1200);
      return send(result ?? (x.message.startsWith("Unrelated") ? "42" : "OK"));
    }
  };
}
