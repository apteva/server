# Test permissions and approvals with Work

## Connect a read-only tool

Use a test project you own with a running **Planner** and a connected model. Note its current access first. These exercises use provider allowance and public weather data. Permissions determine which tools Planner can use. Approval rules determine when a call needs a decision.

1. Choose **Integrations → Add integration → OpenMeteo**. Name the project connection **Weather**, enable **Expose tools to agents** and connect. No API key is needed.
2. Select **None**, enable only `get_current_weather` and continue to **Agent access**. Choose **Planner**. Set **All tools → Use default** and **Approval preset → Learn · Ask before first use**.
3. Under **Tool permissions and approver**, confirm **Default → Allow**, the tool inherits the default, **Approver → Owner** and **Reviewer → Human only**. Review and apply only the expected change.

For an existing test connection use **Agents → Planner → Edit agent → Permissions → Weather → Manage**. Use a test agent with no saved Weather permissions. Give Planner the following instructions for this exercise and restore the original instructions afterwards.

> Use the connected weather tool for fresh weather requests. Make one lookup per assignment. Wait for required approval and return the temperature and observation time to the work item. If refused, stop and explain the refusal.

For each lookup below, use **Work → New work**, enter the city as the title, select **Planner** and **Now**, paste the instructions and click **Create work**. Wait for each result in **Work → History** unless the exercise requests two items at once.

- [ ] Weather shows Learn and zero saved permissions for Planner.

## Approve one call

Create **Paris** using **Work → New work → Planner → Now**.

> Check the current weather in Paris, France using Weather. Make one fresh lookup and return the temperature here.

In **Inbox → Open**, select **Review**. Expand **Details** to verify the tool and coordinates. Choose **Approve** for this call only. Planner receives the decision and performs the lookup. Open Paris in **Work → History** and read **Result**.

- [ ] Paris returned one reading. Recent approvals shows one decision and no permission was saved.

## Reject a different lookup

Create **Madrid** as a new work item.

> Check the current weather in Madrid, Spain using Weather. Make one fresh lookup and return the temperature here.

Open the pending request from Madrid in **Work → Open** and from **Inbox** in separate tabs. Reject it in one. If the second tab still shows the request, try the opposite decision there. Refresh both tabs.

- [ ] The duplicate request cleared or refused the conflicting decision. History shows one outcome and no fresh Madrid reading.

## Remember access across work items

Create **Lyon**.

> Check the current weather in Lyon, France now. Use Weather for a fresh reading.

In Inbox, expand **Approve & remember**. For this public lookup check for **Any arguments** and select **For 1 hour**. Selecting the duration approves this call immediately. This permission covers Planner’s selected tool on this connection across the project. Other agents and tools keep their own rules.

If the menu says **Same arguments only**, a different city may prompt again. Check the tool and access policy before continuing. Standalone work has no conversation scope.

Create **Berlin** as a separate assignment after Lyon finishes.

> Check the current weather in Berlin, Germany now. Use Weather for a fresh reading.

Verify the result in History. Open **Agents → Planner → Edit agent → Permissions → Weather → Manage**. Under **Remembered permissions**, revoke the test grant and choose **Review access → Apply access** before continuing.

- [ ] Berlin reused the permission across two independent work items. I revoked it.

## Give access an expiry

Create **Copenhagen**.

> Get a fresh reading for Copenhagen, Denmark using Weather. Return the current temperature.

Choose **Approve & remember → Custom permission… → Duration → Project · Until a date**. Select a local time several minutes ahead. Leave **Only these exact arguments** off for this public read and choose **Approve and remember**.

Before expiry, create **Helsinki**.

> Use Weather for a fresh lookup in Helsinki, Finland. Return the temperature.

After the chosen time passes, create **Stockholm**.

> Use Weather for a fresh lookup in Stockholm, Sweden. Return the temperature.

Reject the new request. Remove the expired entry from Permissions if still listed and apply the change.

- [ ] Helsinki succeeded before expiry. Stockholm needed approval after expiry.

## Restart and revoke

Create **Lisbon** and choose **Approve & remember → Always for this project** for the public lookup.

> Use Weather for a fresh temperature reading in Lisbon, Portugal.

Once the result appears in History, stop and start Planner under **Agents**. When it is running, create **Vienna**.

> Use Weather for a fresh temperature reading in Vienna, Austria.

In **Agents → Planner → Edit agent → Permissions → Recent approvals**, check usage for the Lisbon grant. Then open **Weather → Manage → Remembered permissions**, select **Revoke** and choose **Review access → Apply access**. Leave Planner running. Create **Rome** and reject the request.

> Use Weather for a fresh temperature reading in Rome, Italy.

- [ ] Vienna succeeded after restart without another prompt. Rome asked again immediately after revocation.

## Require approval every time

Set **All tools → Ask before every call** in Planner’s Weather access. Keep **Learn** selected. Review and apply. Create **Oslo 1** and **Oslo 2** separately using the same instructions. Wait for the first result before creating the second.

> Check the current weather in Oslo, Norway using Weather. Make one new lookup.

Approve the first and reject the second. The all-tools rule takes priority over Learn. Next choose **All tools → Block all calls**, review and apply, then create **Dublin**. A blocked tool may be unavailable to Planner.

> Use Weather for one fresh temperature reading in Dublin, Ireland. If unavailable, explain why and stop.

- [ ] Oslo needed two decisions with no remember option. Dublin produced neither an approval nor a fresh reading.

## Check a rule on one argument

Set **All tools → Use default** and **Approval preset → Cautious · Ask before changes**. Under **Argument rules**, choose `get_current_weather`. Enter `timezone` for the argument and `"Europe/Paris"` including quotes for the JSON value. Choose **Ask every time → Add rule**. Review and apply.

Create **Paris rule**.

> Use get_current_weather for Paris, France. Explicitly set the timezone argument to Europe/Paris. Return the current temperature.

Inspect the arguments before deciding. An omitted or different value does not match. Reject the matching request. Wait for the result, remove the rule and apply. Create **Paris retry** with the same instructions.

- [ ] Rejection stopped the first lookup. The new assignment ran under Cautious without another decision.

## Ask another agent for advice

Start a second test agent called **Auditor** with the following instructions. It needs no Weather connection. It sees the selected tool and its arguments, so use only public test data.

> Review assigned approval requests. Recommend approval for a read of public current weather. Escalate anything else. Use system_review with the assigned request ID and a short reason. Never perform the lookup.

In Planner’s Weather access choose **Learn** and set **Reviewer** to Auditor’s project key. Choose **get_current_weather** and **Recommend to person**. Review and apply. Assign **Toronto** to Planner.

> Check the temperature in Toronto, Canada now with one fresh Weather lookup.

Wait for the recommendation and refresh Inbox. Read the advice, then select **Approve** once. If Auditor is unavailable the person can still decide.

- [ ] Auditor gave advice. Planner waited for my approval.

## Delegate one read

Change **Reviewer authority** to **Decide one eligible read**. Review and apply. Create **Tokyo** and leave the Inbox request alone during review.

> Use Weather to check the current temperature in Tokyo, Japan. Make one fresh lookup.

Inspect **Recent approvals** for Auditor’s decision and **Used once**. Check **Work → History** for Planner’s result. Approval for changes and mandatory checks stays with a person. An escalation, an unavailable reviewer or a ten-minute timeout leaves the human request pending.

Return to **Weather → Manage**, set **Reviewer → Human only**, review and apply. Stop Auditor.

- [ ] Auditor decided one eligible read. Planner performed the lookup and I restored human review.

## Keep two approvals separate

Choose **All tools → Ask before every call**, **Owner** and **Human only**. Remove any saved test grants, review and apply. Create **Morning** and **Evening** in Work with the same instructions. Assign both to Planner before deciding either request.

> Look up the current weather in Paris, France with the weather tool. Return the temperature in Celsius.

Wait for both requests and restart Planner. Open Morning in Work and approve once. In Inbox, check that Evening still requires a decision. Choose **Open work**, verify the title and reject it. Check both results in History.

Restore Planner’s instructions and original Weather access, remove any remaining test permissions and apply the changes. Stop the test agents when finished.

- [ ] Only Morning used the tool. Evening remained separate. I restored the test settings.
