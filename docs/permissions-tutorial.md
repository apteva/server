# Test permissions and approvals

## Set up a safe lookup

Use a **test project** you own. Each agent turn uses your provider allowance. These exercises query public weather only. Use separate messages and wait for each result before continuing.

1. In **Agents**, create and start **Planner** with your Codex connection. Give it the instructions below. If you already have a test agent, check its name under Agents. A chat named Planner can still belong to Helper.
2. Open **Integrations → Add integration → OpenMeteo**. Name the project connection **Weather**, enable **Expose tools to agents** and connect. No API key is needed.
3. Choose **None**, select only `get_current_weather` and continue to **Agent access**. Check **Planner**. Leave **All tools** at **Use default** and select **Learn · Ask before first use** under **Approval preset**.
4. Under **Tool permissions and approver**, confirm **Default** is **Allow**, **Approver** is **Owner**, and the weather tool inherits the default. Keep **Reviewer** at **Human only**. Select **Review access**, check only Planner’s Weather access changes and choose **Apply access**.

> Use the connected weather tool for fresh weather requests. Make one lookup per request, wait for required approval and report the temperature and observation time. If refused, stop.

- [ ] In Agents → Planner → Capabilities → Permissions, Weather shows Learn and zero saved permissions.

## Approve one call

Open **Chat** and choose a conversation whose agent is **Planner**. Send this message.

> Check the current weather in Paris, France now using OpenMeteo. Make one fresh lookup and give me the temperature.

Open the request in **Inbox**. Check the agent, tool and location in the details. Coordinates are normal. A request means the lookup is waiting. Select **Approve** without opening **Remember this permission**.

- [ ] Planner returns one result in the original conversation. Recent approvals shows the decision and no permission was saved.

## Reject a different lookup

> Check the current weather in Madrid, Spain now. Use Weather for a fresh reading.

Open the same pending approval in Chat and Inbox in separate tabs. Choose **Reject** once. If the other tab still shows the request, try the opposite decision there. Refresh both tabs.

- [ ] The other tab clears or refuses the conflicting decision. History has one outcome. Planner reports the refusal without a fresh Madrid result.

## Remember a conversation

> Check the current weather in Lyon, France now. Use Weather for a fresh reading.

In the approval expand **Remember this permission**. Select **This conversation**. By default only identical tool arguments match. For this public lookup check **Include other arguments for this tool** so a different city also matches. Choose **Review future access**, read the scope and select **Approve and remember**.

> Check the current weather in Berlin, Germany now. Use Weather for a fresh reading.

Send the Berlin request here, then in a **new conversation** with Planner. Reject the new request. Under **Agents → Planner → Capabilities → Permissions**, open **Weather → Manage**. Under **Remembered permissions**, choose **Revoke**, then **Review access → Apply access**.

- [ ] Berlin worked in the original conversation. The new one required a decision. The saved permission is now gone.

## Give access an expiry

> Get a fresh reading for Copenhagen, Denmark using Weather. What is the current temperature?

Choose **Remember this permission → Until a date**. Select a local time a few minutes ahead. Include other arguments for this public tool. Review and approve. Try another city in a new Planner chat before expiry. After the deadline send the request below.

> Use Weather for a fresh lookup in Stockholm, Sweden now.

Reject the new request. Remove the expired entry from Permissions if still listed and apply the change.

- [ ] The second chat could use the read before expiry. Stockholm needed approval after expiry.

## Restart and revoke

> Use Weather for a fresh temperature reading in Lisbon, Portugal.

Select **Project · Until revoked** and include other arguments. Review and approve. Once the reply arrives, stop and start Planner under **Agents**. Open a new conversation and send the next message.

> Use Weather for a fresh temperature reading in Vienna, Austria.

In **Permissions**, open **Weather → Manage**, revoke the saved permission and apply the change. Leave Planner running. Send the next message and reject the request.

> Use Weather for a fresh temperature reading in Rome, Italy.

- [ ] Vienna succeeded after restart without another prompt. Rome asked again immediately after revocation.

## Require approval every time

In Planner’s Weather access set **All tools → Ask before every call**. Keep **Learn** selected. Review and apply. Send the following message twice, waiting for the first answer before sending it again.

> Check the current weather in Oslo, Norway using Weather. Make one new lookup.

Approve the first request and reject the second. The all-tools rule takes priority over Learn. Next set **All tools → Block all calls**, review and apply, then ask for a fresh reading in Dublin. A blocked tool may be unavailable to the agent.

- [ ] Oslo required two separate decisions with no remember option. Dublin produced neither an approval nor a fresh reading.

## Check a rule on one argument

Set **All tools → Use default** and **Approval preset → Cautious · Ask before changes**. This permits ordinary reads. Under **Argument rules**, choose `get_current_weather`. Enter `timezone` for the argument and `"Europe/Paris"` including quotes for the JSON value. Choose **Ask every time → Add rule**. Review and apply.

> Use get_current_weather for Paris, France. Explicitly set the timezone argument to Europe/Paris. Give me the current temperature.

Check the actual arguments before deciding. An omitted or different value does not match. Reject the request. Remove the rule and apply. Repeat the prompt.

- [ ] A matching call required approval. After removal the same read ran under Cautious without a decision.

## Ask another agent for advice

Create and start a second test agent called **Auditor** with the instructions below. It needs no Weather connection. It will see the selected tool and its arguments, so use only public test data.

> Review assigned approval requests. Recommend approval for a read of public current weather. Escalate anything else. Use system_review with the assigned request ID and a short reason. Never perform the lookup.

In Planner’s Weather access choose **Learn** and set **Reviewer** to Auditor’s project key. Choose **get_current_weather** and **Recommend to person**. Review and apply.

> Check the temperature in Toronto, Canada now with one fresh Weather lookup.

Wait for the recommendation and refresh Inbox. Read the advice, then choose **Approve** once. If the reviewer is unavailable the person can still decide.

- [ ] Auditor gave advice. The lookup waited until I approved it.

## Delegate one read and clean up

Change **Reviewer authority** to **Decide one eligible read**. Review and apply. Send the next message. Leave the Inbox request alone while Auditor reviews it.

> Use Weather to check the current temperature in Tokyo, Japan. Make one fresh lookup.

Inspect **Recent approvals**. A delegated decision covers one eligible read. The requesting agent executes it. Approval for changes and mandatory checks stays with a person. An escalation, an unavailable reviewer or a ten-minute timeout leaves the human request pending.

Return to **Weather → Manage**. Set **Reviewer → Human only**, revoke any saved permissions and restore your original rules or uncheck Planner to remove access. Review and apply. Stop the test agents when finished.

- [ ] The decision identifies Auditor, Planner returned one result and the test left no saved access or delegated reviewer.

## Approve one assignment at a time

In the test project, start Planner. Under **Integrations → Weather → Manage**, grant Planner only `get_current_weather`. Choose **Ask before every call**, **Owner** and **Human only**. Remove saved allowances for this test. Review and apply.

Use **Work → New work** twice. Assign both items to Planner, name them **Morning** and **Evening** and give each the same instructions.

> Look up the current weather in Paris, France with the weather tool. Return the temperature in Celsius.

Wait for both requests. Restart Planner from Agents. Open Morning in Work and approve once. In Inbox, check that Evening still requires a decision. Choose **Open work**, confirm its title and reject it. Check **Work → History** and Planner’s permission history. Restore Planner’s original access in Weather and stop the test agent.

- [ ] Only Morning used the tool. Evening remained separate and no future access was granted.
