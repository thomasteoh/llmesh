# Performance

This page explains the figures on the **Performance** page and how to use them to find out why a model is slow.

## What is measured

The router times each attempt to run a request. A request that was retried has several.

| Figure | From | To |
|---|---|---|
| **Queue wait** | The request joins the queue | It is sent to a client. First attempts only |
| **First token** | Sent to the client | The first piece of the answer. Streamed answers only |
| **Response time** | Sent to the client | The end of the answer |

| Figure | Meaning | Counted when |
|---|---|---|
| **Generation speed** | Tokens a second while answering | At least 8 tokens were generated |
| **Prompt speed** | Tokens a second while reading the prompt, without cached tokens | At least 50 tokens were read |
| **Cached** | The share of prompt tokens the backend reused | The backend reports it |

Speeds come from the backend's own timings if it reports them, as llama.cpp does. Otherwise the router works them out from when the answer arrived, for streamed answers. Those include network time.

**Attempts** counts them by result. An attempt that the caller stopped is not a failure.

## Read the charts

Choose a period from 1 hour to 30 days, and a model or client if you want only one. Seeing clients takes the permission `fleet.view`.

The line is the median: half of the requests were faster and half slower. The shading reaches from there to the slowest 5%. A line that stays flat while the shading grows means that a few requests have a problem and most do not. Splitting by model or client shows medians only.

**Time each point covers** sets how many requests go into one point:

| Period | Choices |
|---|---|
| 1 hour | 1, 5 or 15 minutes |
| 6 hours | 5, 15 or 30 minutes, 1 hour |
| 24 hours | 15 minutes, 1, 3 or 6 hours |
| 7 days | 1, 3 or 6 hours, 1 day |
| 30 days | 6 hours, 1 day, 1 week |

**Auto** picks the shortest that still leaves about three requests or more in a typical point. Choose a longer one if the line jumps about, because the median of one or two requests says little. Points line up with your clock: days start at your midnight and weeks on Monday.

## Find out why a model is slow

Start with **Response time** and see which part of it, or of the wait before it, has grown.

| What you see | Likely cause | Next |
|---|---|---|
| **Queue wait** is high, the rest is normal | Too few slots for the requests | Add a client, or an [alias](aliases.md) with a second tier. Look at who fills the queue |
| **First token** is high and prompts are long | The model reads the prompt each time | Look at **Cached**. If it is low, see [Drop system prompt lines](optimization.md#drop-system-prompt-lines) |
| **First token** is high and prompts are short | The backend is loading a model, or has its own queue | Compare the client's slots with what the backend can run at once |
| **Generation speed** falls as **Jobs at once** rises | The slots share the hardware | Lower the client's limit, if single answers matter more than the total |
| **Generation speed** is low on one client only | That machine | Compare with others in the breakdown by **Client** |
| **Prompt speed** falls for larger prompts | Normal up to a point. A sharp fall suggests that memory has run out | Check the backend's memory use |
| **Attempts** shows failures | Retries add time that the other figures do not show | List **Failed only** |

The **Breakdown** compares models, clients, prompt sizes and the number of jobs a client had. Compare one thing at a time: choose a model first, then look at the sizes. Otherwise a client can seem slow because it has the larger model.

## The request list

**Requests** has a row for each attempt: when it ended, the model, client and user, the result and its timings. It can be put in order of the slowest by any of them. Clicking a chart lists one period.

| Result | Meaning |
|---|---|
| ok | Finished |
| error | The backend or client reported an error |
| limited | The backend is limiting requests |
| lost | The client disconnected or gave the job back |
| timeout | The client went silent or took too long |
| stopped | The caller cancelled or disconnected |

**Export CSV** gives up to 100,000 rows. People see their own requests. Seeing everyone's takes a permission that operators, auditors, admins and owners have.

The list holds no prompts or answers. The router keeps it for 30 days and at most 500,000 rows. `request_log.keep_days` changes the days, and 0 turns the log off. This page then stays empty, and the [webhook](webhooks.md) events about failing models are not sent.

## Other places

- `/metrics` has medians and the slowest 5% and 1% for the last 10 minutes, for a monitoring system. See [Metrics and health](../reference/metrics.md).
- The dashboard has token counts and cost for up to 90 days.
- `/portal/api/performance` and `/portal/api/requests` return this page's figures as JSON. See [Portal API](../reference/portal-api.md).

To compare two backends or settings, send the same requests to each with `model@client`, one after the other, and turn off [Repeat stored answers](optimization.md#repeat-stored-answers) while you do.
