# Test work items

## Finish a task right away

Use a test project you own. Each agent turn uses your provider allowance.

In **Agents → New agent**, create **Planner** with a connected model and no app or integration access. A short description of the role is enough. Here’s one you can use.

> Help me organize my day, plan meetings and draft messages.

1. Save and start Planner. Open **Work → New work**. Title it **Friday reminder** and select **Planner** under **Assign to**.
2. Keep **Now** selected. Leave **Deadline** empty. Paste this into **Instructions**.

> Draft a one-sentence reminder for the team meeting this Friday at 10 AM in Cedar Hall. Use only these details. Return the draft here. Do not send it.

3. Click **Create work**. Open **Work → History**, expand **Friday reminder** and read **Result**. If it’s still under **Open**, give Planner a moment.

- [ ] The draft mentions Friday, 10 AM and Cedar Hall. It finished without a schedule, question or approval.

## Save a brief and assign it

This time, leave out the venue so Planner needs one answer.

1. Open **New work**. Title it **Venue**. Keep **Now** and **Unassigned**. Paste these instructions.

> Draft a short invitation for Friday at 10 AM. Ask me where we’re meeting before you write it. Don’t send the invitation.

2. Click **Create work**. In **Open → All agents**, find Venue. It stays there until someone takes it.
3. Choose **⋯ → Assign** beside Venue. Select **Planner** and click **Assign**. That hands it to Planner immediately. Wait for **Waiting** and leave the question open.

Apteva links the question to Venue. You can follow it from Dashboard or go straight to Inbox.

- [ ] Venue stayed unassigned until I assigned it. Planner is waiting for my answer.

## Follow the item on Dashboard

This step is optional. Leave the question open while you try the widgets.

1. In the same project, choose **Dashboard → Add widget**. Find **Work**, set **Show** to **Waiting** and click **Add**.
2. Add **Upcoming** with **Time range → Next 7 days**. Reuse existing widgets if you have them.
3. Open Venue from the Work widget and check that its question is still there.

Waiting for a person has no scheduled start. Upcoming can be empty until you plan the later exercise.

- [ ] The Work widget opens the same Venue item with its pending question.

## Answer once from Inbox

For an optional restart check, stop and start your test Planner under **Agents** before answering. Wait until it is running.

Open **Inbox → Open**, find Planner’s question and choose **Reply**. Check the question, then enter the venue in **Your answer**.

> Cedar Hall

Click **Send answer** once. Check the bell and the expanded Venue item. Inbox, the bell and Work all point to the same request. The answer goes straight back to Planner on Venue.

- [ ] I answered once and the question cleared from Inbox and the bell.

## Read the result and history

In **Work → History**, expand **Venue** and check **Result** for a Friday invitation naming Cedar Hall. Compare it with **Friday reminder**. Each has its own instructions, result and history.

Read **Work history** from creation to completion. When Planner reports milestones, they appear under **Progress**. If Venue is still under **Open**, expand it to check for another question or a problem.

Optional practice. Create an unassigned brief, then use **⋯ → Set deadline**. It stays under Open. A deadline says when the result is due. Use **⋯ → Cancel work** with a reason to close the practice item.

- [ ] Both drafts are in History and I can tell which item needed an answer.

## Give Planner two weather checks

Try two independent assignments. Planner has enough information for both, but needs your permission to use a tool. This optional exercise uses public weather data. You can skip it and go straight to scheduling.

**Set up Weather once.** In your test project, choose **Integrations → Add integration → OpenMeteo**. Name it **Weather**, enable **Expose tools to agents** and connect. Select **None**, filter the tools by **current** and enable only the one for current weather. Continue to agent access. Select **Planner**. Set **All tools → Use default**, **Approval preset → Learn · Ask before first use** and **Reviewer → Human only**. Under **Tool permissions and approver**, check **Approver → Owner**. Review and apply only this change. If Weather is already connected, check these settings under **Agents → Planner → Edit agent → Permissions → Weather → Manage**. Use a test agent with no saved Weather grants.

1. Choose **Work → New work**, assign **Paris** to **Planner** and keep **Now** selected. Create the item using these instructions.

> Check the current temperature in Paris, France using Weather. Make one fresh lookup.

2. Create **Madrid** the same way before deciding either request.

> Check the current temperature in Madrid, Spain using Weather. Make one fresh lookup.

3. When both are waiting, expand **Paris** in Work. Choose **Review**, check the tool and location under **Details**, then select **Approve** once. Planner performs the lookup.
4. In **Inbox → Open**, review the remaining request. Select **Open work** to verify the Madrid item. On that item choose **Review → Reject**. In **Work → History**, compare the results. Madrid may show **Failed** with a reason because you declined the lookup.

If an item finishes without asking, read its result before retrying. Check the Weather setup above. Neither decision should save future access. If you skip the last exercise, restore Planner’s original Weather access now.

- [ ] Paris returned a reading. Madrid still needed its own decision and finished without a lookup.

## Schedule one start for later

Start a new item called **Monday agenda**. Assign it to **Planner**, choose **Later** and paste these instructions.

> Draft a three-point agenda for Monday’s team meeting covering progress, blockers and next steps. Return the agenda here. Do not send it.

1. Set **Start time** five minutes ahead in the displayed time zone. Set **Deadline** for tomorrow afternoon. Choose **Schedule work**.
2. In **Upcoming**, expand Monday agenda. Select **Open work** and bookmark the link. If you added the Upcoming widget, check it now.
3. Try **⋯** beside Monday agenda to change its start. Save, restart your test Planner and check the new time in Upcoming.
4. Wait for the start or choose **⋯ → Run now** to use the one-time start early. Follow the bookmarked item through Open to History. Check again after the scheduled time.

- [ ] One agenda finished under the original link. The scheduled time passed without a duplicate.

## Try a repeating task

Use a short test and stay until you cancel it. Each occurrence can use model allowance. This exercise needs no Weather connection.

1. In **New work**, title it **Room check**, select **Planner** and choose **Recurring → Every minute**. Paste the instructions and click **Schedule work**.

> Each time this runs, ask me which room to use. Once I answer, confirm the room in one sentence.

2. Wait for the first question, then leave it unanswered through the next scheduled start. In **Upcoming**, expand Room check. Look for **Last skipped**. Check **Work → Open** for just one Room check, then return to **Upcoming**. A recurring trigger skips a run while its previous item is still open.
3. Choose **⋯ → Pause** on the trigger. Answer **Cedar Hall** in Inbox. Check History for the first result.
4. **Resume** the trigger from Upcoming. Wait for the next question. Choose **⋯ → Cancel trigger → Confirm cancellation** before answering **Maple Room**. Cancelling future runs leaves the current assignment intact.
5. Check for two separate results and confirm Room check is gone from Upcoming. If you stop early, cancel the trigger even if paused and close any open test item.

Each run needs a fresh answer. If you see a previous room used again, pause the trigger and check the instructions on Room check.

- [ ] The overlapping run was skipped. The next item had its own answer. I removed the repeating trigger.

## Let the next run reuse access

This optional exercise uses the Weather setup from **Give Planner two weather checks**. Stay until you cancel the trigger. Each run uses model allowance and can make a public lookup.

1. In **New work**, name the item **Weather check**. Choose **Planner → Recurring → Every minute**. Use these instructions and choose **Schedule work**.

> Check the current temperature in Lisbon, Portugal using Weather. Make one fresh lookup.

2. Open the first **Weather check** under **Work → Open**. Choose **Review → Approve & remember**. For this public lookup, verify **Any arguments** and select **For 1 hour**. This approves the first call immediately and covers Planner’s use of this tool on this connection throughout the project, including other assignments.
3. After the first result appears in History, wait for the next run to finish. Check that the two results have separate work items and only one approval was needed.
4. In **Upcoming**, choose **⋯ → Cancel trigger → Confirm cancellation** beside Weather check. This stops future runs. Remove the saved access separately.
5. Go to **Agents → Planner → Edit agent → Permissions → Weather → Manage**. Under **Remembered permissions**, select **Revoke** for the test grant, then **Review access → Apply access**.
6. In **Work → New work**, create **Lisbon retry**. Choose **Planner** and **Now**, paste the Lisbon instructions again and click **Create work**. Wait for the new request and **Reject** it.
7. If Planner started without Weather, return to **Weather → Manage**, uncheck Planner and choose **Review access → Apply access**. Otherwise restore its original access. Stop agents created for testing.

**If you only see Approve and Reject**, pause the trigger while checking the setup. **Ask before every call** requires a new decision on each run. Keep that setting if it was intentional. Cancel the test trigger before leaving.

- [ ] I saw two independent results, cancelled future runs and confirmed a new item needed approval after revocation.
