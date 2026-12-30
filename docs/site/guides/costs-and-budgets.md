# Costs and budgets

This page covers giving models a price, reading what use has cost, and stopping a key, user or team at a limit.

## Set prices

The **Settings** page has a **Model pricing** section. Prices are per million tokens, up to 1,000,000.

| Field | Meaning |
|---|---|
| Input | Prompt tokens the backend evaluated |
| Cached input | Prompt tokens the backend took from its cache. Blank means the same as input |
| Output | Generated tokens, including reasoning if the backend counts it |
| Basis | **Charged** for an API that bills you, **estimated** for your own hardware. The default is estimated |

Totals show charged and estimated costs separately and never add them.

A model with no price, or with zero for all three, counts as unpriced and adds no cost. The currency is a label of up to 8 characters, `USD` by default. Nothing is converted, so give every price in the same currency.

!!! warning
    Prices apply to all recorded use when it is displayed, not only to new use. Changing one changes past figures. Export the usage first if you need the old ones.

## Estimate a price for local hardware

Electricity gives a lower bound. A machine drawing 400 W more under load, at 0.30 per kWh, costs 0.12 an hour. At 50 output tokens a second it generates 180,000 tokens an hour, which makes 0.67 per million output tokens. Several slots running at once raise the tokens per hour and lower the price.

The speed for your own models is on the [Performance](performance.md) page.

## Set a budget

A budget has up to four limits: tokens per day, tokens per month, cost per day and cost per month. Blank means no limit, and 0 allows nothing.

| For | Set by |
|---|---|
| A key | Whoever manages the key |
| A user or a team | People with the permission `budget.manage` |

All of them apply together. A request passes only if the key and its owner are both under every limit.

Days and months are in UTC. A day starts at 00:00 UTC, and a month on the 1st.

### What happens at the limit

New requests get a 429 until the next period starts:

```json
{"error": {
  "message": "request refused: the token budget of this API key for today is used up; it resets at 2026-12-30 00:00 UTC",
  "type": "insufficient_quota"
}}
```

`Retry-After` gives the seconds until then. The refusal has no `Retry-After` when the limit is 0.

- The router checks budgets when a request arrives and counts its tokens when it ends. Requests that are already accepted run to the end, so use can pass the limit by what was running and waiting. Lower the key's [requests at once](keys.md#requests-at-once) to narrow that.
- Cost limits count charged and estimated costs together. When one is reached, unpriced models still work. An alias then uses only its unpriced models.
- Token limits count input, cached input and output.
- Replacing a key with one of the same name and owner does not reset its budget.

The [webhook](webhooks.md) event `budget.reached` reports it to another system.

## What is counted

| Case | Counted as |
|---|---|
| The backend reports usage | Its figures |
| The backend reports none | An estimate of one token per 4 bytes |
| An alias tries again for a valid answer | All tries |
| An answer repeated from [stored answers](optimization.md#repeat-stored-answers), or shared by identical requests | Nothing for the repeat |

The dashboard breaks usage down by model, key and client. The router keeps 90 days.

llmesh's costs are its own arithmetic on token counts. Providers also bill for things it does not see, such as cache writes and server tools. Their invoice is the authority.
