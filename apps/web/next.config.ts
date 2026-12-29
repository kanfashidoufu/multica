import type { NextConfig } from "next";
import { config } from "dotenv";
import { resolve } from "path";
import {
  resolveDevDocsUrl,
  resolveDevRemoteApiUrl,
  resolveDocsUrl,
  resolveRemoteApiUrl,
} from "./config/runtime-urls";
import { createMDX } from "fumadocs-mdx/next";

// Load root .env so local next.config.ts rewrites see REMOTE_API_URL / DOCS_URL.
// Production requests use proxy.ts runtime rewrites, which read process.env
// when the Next.js server runs instead of baking these URLs at build time.
config({ path: resolve(__dirname, "../../.env") });

// `next dev` falls back to the conventional localhost upstreams; builds use
// the strict resolvers so prebuilt images keep unset upstreams unproxied.
const isDev = process.env.NODE_ENV === "development";
const remoteApiUrl = isDev
  ? resolveDevRemoteApiUrl(process.env)
  : resolveRemoteApiUrl(process.env);
const docsUrl = isDev
  ? resolveDevDocsUrl(process.env)
  : resolveDocsUrl(process.env);

const parseAllowedDevOrigin = (origin: string) => {
  const trimmed = origin.trim();
  if (!trimmed) {
    return undefined;
  }

  try {
    return new URL(trimmed).hostname;
  } catch {
    try {
      return new URL(`http://${trimmed}`).hostname;
    } catch {
      return trimmed.replace(/:\d+$/, "");
    }
  }
};

// Next.js compares dev resource origins by hostname, not host:port.
// Build this from browser-facing origins so LAN IP access can hydrate in dev.
const allowedDevOrigins = [
  process.env.FRONTEND_ORIGIN,
  ...(process.env.CORS_ALLOWED_ORIGINS?.split(",") ?? []),
]
  .map((origin) => (origin ? parseAllowedDevOrigin(origin) : undefined))
  .filter((origin): origin is string => Boolean(origin));

const uniqueAllowedDevOrigins = [...new Set(allowedDevOrigins)];

const nextConfig: NextConfig = {
  ...(process.env.STANDALONE === "true" ? { output: "standalone" as const } : {}),
  // Opt-in for CI jobs where `turbo typecheck` (TypeScript 7) already checks
  // @multica/web after `next typegen`, avoiding a duplicate TypeScript 6 pass
  // inside `next build`. Local and release builds keep typechecking enabled.
  ...(process.env.NEXT_SKIP_TYPECHECK === "1"
    ? { typescript: { ignoreBuildErrors: true } }
    : {}),
  // Otherwise `next dev` writes a generic apps/web/AGENTS.md; agent guidance
  // lives in the root AGENTS.md.
  agentRules: false,
  transpilePackages: ["@multica/core", "@multica/ui", "@multica/views", "@multica/ee"],
  experimental: {
    // Workspace pages are client components over TanStack Query, so a route's
    // RSC payload is the same on every visit. Reusing a visited or prefetched
    // one for 30s lets a click (an Inbox notification, back to an issue just
    // read) render without a server round trip first (MUL-9538).
    staleTimes: { dynamic: 30 },
  },
  ...(uniqueAllowedDevOrigins.length > 0
    ? { allowedDevOrigins: uniqueAllowedDevOrigins }
    : {}),
  images: {
    formats: ["image/avif", "image/webp"],
    qualities: [75, 80, 85],
    localPatterns: [
      { pathname: "/images/**", search: "" },
      { pathname: "/usecases/**", search: "" },
    ],
  },
  async redirects() {
    return [
      {
        // Some daemons were set up with the website as their server URL. Send
        // them to the API origin at the edge instead of proxying every
        // heartbeat and poll. Only the hosted production site matches; other
        // deployments keep the rewrites below, with their own API origin.
        // Temporary, so clients never cache it.
        source: "/api/daemon/:path*",
        has: [{ type: "host", value: "multica\\.ai" }],
        destination: "https://api.multica.ai/api/daemon/:path*",
        permanent: false,
      },
    ];
  },
  async rewrites() {
    return {
      // Run before file-system routes so /docs isn't shadowed by the
      // [workspaceSlug] dynamic segment.
      beforeFiles: docsUrl
        ? [
            {
              source: "/docs",
              destination: `${docsUrl}/docs`,
            },
            {
              source: "/docs/:path*",
              destination: `${docsUrl}/docs/:path*`,
            },
          ]
        : [],
      afterFiles: remoteApiUrl
        ? [
            {
              source: "/v1/:path*",
              destination: `${remoteApiUrl}/v1/:path*`,
            },
            {
              source: "/api/:path*",
              destination: `${remoteApiUrl}/api/:path*`,
            },
            {
              source: "/ws",
              destination: `${remoteApiUrl}/ws`,
            },
            {
              source: "/collab",
              destination: `${remoteApiUrl}/collab`,
            },
            {
              source: "/health",
              destination: `${remoteApiUrl}/health`,
            },
            {
              source: "/mcp",
              destination: `${remoteApiUrl}/mcp`,
            },
            {
              source: "/w/:slug/mcp",
              destination: `${remoteApiUrl}/w/:slug/mcp`,
            },
            {
              source: "/.well-known/oauth-protected-resource",
              destination: `${remoteApiUrl}/.well-known/oauth-protected-resource`,
            },
            {
              source: "/.well-known/oauth-protected-resource/:path*",
              destination: `${remoteApiUrl}/.well-known/oauth-protected-resource/:path*`,
            },
            {
              source: "/.well-known/oauth-authorization-server",
              destination: `${remoteApiUrl}/.well-known/oauth-authorization-server`,
            },
            {
              source: "/.well-known/openid-configuration",
              destination: `${remoteApiUrl}/.well-known/openid-configuration`,
            },
            {
              source: "/oauth/register",
              destination: `${remoteApiUrl}/oauth/register`,
            },
            {
              source: "/oauth/token",
              destination: `${remoteApiUrl}/oauth/token`,
            },
            {
              source: "/oauth/revoke",
              destination: `${remoteApiUrl}/oauth/revoke`,
            },
            {
              source: "/auth/:path*",
              destination: `${remoteApiUrl}/auth/:path*`,
            },
          ]
        : [],
      fallback: [],
    };
  },
};

const withMDX = createMDX();

export default withMDX(nextConfig);
