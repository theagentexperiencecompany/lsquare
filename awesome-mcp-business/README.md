# Awesome MCP Business

Everything you need to run an MCP server as part of your business.

Most MCP lists catalog servers. This one is for the teams behind them: product, growth and engineering people who ship an MCP server for their own product and need to plan it, build it, get it discovered, measure it and make it pay.

Maintained by [LSquare](https://lsquare.io). Contributions welcome, see [Contributing](#contributing).

## Contents

- [Plan](#plan)
- [Build](#build)
- [Test and Measure](#test-and-measure)
- [Distribute](#distribute)
- [Monetize](#monetize)
- [Case studies](#case-studies)
- [Reading](#reading)

## Plan

Deciding whether you need an MCP server, which workflows to expose, and remote vs. local.

- [MCP specification](https://modelcontextprotocol.io/specification/latest) - The protocol itself. Worth skimming before scoping anything.
- [OpenAI: Brainstorm plugin use cases](https://developers.openai.com/plugins/plan/use-case) - Choosing user workflows and deciding which need an MCP server.
- [Anthropic: Writing effective tools for agents](https://www.anthropic.com/research/writing-tools-for-agents) - Selecting tools and grouping operations around complete user tasks.

## Build

SDKs and frameworks for building MCP servers.

- [MCP Python SDK](https://github.com/modelcontextprotocol/python-sdk) - Official SDK for building MCP servers and clients in Python.
- [MCP TypeScript SDK](https://github.com/modelcontextprotocol/typescript-sdk) - Official SDK for building MCP servers and clients in TypeScript.
- [FastMCP](https://github.com/PrefectHQ/fastmcp) - Framework for building MCP servers and interactive apps in Python and TypeScript.
- [mcp-use](https://github.com/mcp-use/mcp-use) - Framework for building, testing, and deploying MCP servers and apps.
- [FastAPI-MCP](https://github.com/tadata-org/fastapi_mcp) - Exposes existing FastAPI endpoints as MCP tools.

## Test and Measure

Testing, evaluations, analytics, observability and business outcomes.

- [MCP Inspector](https://github.com/modelcontextprotocol/inspector) - Official visual tool for testing and debugging MCP servers.
- [MCP Conformance](https://github.com/modelcontextprotocol/conformance) - Automated checks against the MCP specification.
- [MCPJam](https://www.mcpjam.com/mcp-testing) - Model-based evaluations, client compatibility, OAuth debugging, and regression testing.
- [Agnost](https://leaderboard.agnost.ai/) - Public MCP benchmarks and server quality scores.
- [Ora](https://ora.ai/) - Agent-readiness scoring for websites, including MCP tool-quality checks and testing how effectively agents complete tasks.
- [PostHog MCP Analytics](https://posthog.com/docs/mcp-analytics) - Tool usage, sessions, agent intent, failures, and missing capabilities; see its [public leaderboard](https://posthog.com/mcp/leaderboard).
- [AgentCat](https://agentcat.com/) - MCP session tracing, usage analytics, and error investigation.
- [LSquare](https://lsquare.io) - Conversion funnels and MCP optimization for business outcomes.

## Distribute

Where to list your server so people and agents can find it.

- [Official MCP Registry](https://registry.modelcontextprotocol.io/) - The official registry of publicly available MCP servers.
- [MCP.so](https://mcp.so) - Community directory of MCP servers and clients.
- [Glama](https://glama.ai/mcp/servers) - MCP server directory with a public API.
- [Smithery](https://smithery.ai) - Registry for finding and installing MCP servers.

## Monetize

Pricing models, metering and billing.

- **Limits tied to seats and plans:** [Figma](https://developers.figma.com/docs/figma-mcp-server/rate-limits-access/) offers higher MCP usage limits with higher seat types and plans.
- **Free starter credits, then a subscription:** [Ref](https://docs.ref.tools/usage/credits) provides 200 free credits, followed by paid plans with monthly allowances.
- **Freemium with paid seats and usage overages:** [Context7](https://context7.com/plans) offers 1,000 free calls monthly, then paid seats and metered additional usage.
- **Free allowance followed by usage billing:** [Exa](https://exa.ai/pricing) and [Firecrawl](https://docs.firecrawl.dev/billing) offer free credits followed by pay-as-you-go usage.
- **MCP included in paid subscriptions:** [Ahrefs](https://docs.ahrefs.com/en/mcp/docs/introduction) and [Semrush](https://www.semrush.com/mcp/) bundle MCP access with eligible paid plans and API unit allowances.
- **Pay per execution:** [Apify](https://docs.apify.com/mcp) charges for Actor runs and supports prepaid access purchased directly by agents.
- **Free MCP access with paid governance:** [Metabase](https://www.metabase.com/docs/latest/ai/mcp) includes MCP on every plan, while tool permissions and MCP analytics require Pro or Enterprise.

## Case studies

Reported business results from MCP servers and AI connectors.

- [Figma MCP results](https://www.sec.gov/Archives/edgar/data/1579878/000162828026035087/q126pressrelease.htm) - Customers above $100K ARR using MCP grew Full seats approximately 70% faster than non-adopters.
- [Asana MCP conversion](https://asana.gcs-web.com/static-files/86e440eb-1208-413f-b60b-9bc5ee9258ef#page=6) - Self-service users combining MCP with Asana had 3–4× higher free-to-paid conversion.
- [Atlassian MCP expansion](https://www.atlassian.com/blog/company-news/shareholder-letter-q1fy27) - MCP customers grew ARR at approximately twice the rate of non-adopters.
- [Apollo API/MCP growth](https://www.linkedin.com/posts/evanlasiewicz_the-amount-of-value-a-gtm-team-can-get-these-activity-7488272454302261248-2S34) - Reported millions in ARR and 135% higher credits per team after expanding API/MCP functionality.
- [HubSpot AI connectors](https://hubspot.gcs-web.com/static-files/29c2f046-2284-4440-a56c-157bb935a34b#page=6) - Connector users had 3× higher paid seat upgrade rates and 13 percentage points higher gross revenue retention.

## Reading

Reports, write-ups and discussions worth your time.

- [Pricing the Unknown: A Paid MCP Server](https://www.pulsemcp.com/posts/pricing-the-unknown-a-paid-mcp-server) - Ref's founder on free credits, subscription pricing, and the costs of running a paid MCP server.
- [Insight, not access: why I built a paid MCP for eBay sellers](https://flipintel.net/founder-notes) - Flip Intel's founder on flat subscriptions, trial design, onboarding, and operating costs.
- [How to Monetize an MCP Server: Charge for the Work, Not Access](https://aimdoc.ai/blog/monetize-mcp-server) - Aimdoc's case for keeping MCP access free and charging for the work completed through it.
- [From Product-Led Growth to Agent-Led Growth](https://www.linkedin.com/pulse/from-product-led-growth-agent-led-lisa-akselrod-mg4lf/) - Lisa Akselrod on how agent users change software distribution, pricing, and growth.
- [How to set up MCP analytics and error tracking](https://posthog.com/tutorials/mcp-analytics) - PostHog tutorial on instrumenting tool calls.

## Contributing

Pull requests welcome. Read the [contribution guidelines](CONTRIBUTING.md) first.

## License

[CC0 1.0](LICENSE)
