// Single import surface for the generated v1 contract.
//
// Consumers import `paths` and `components` from here rather than the
// `.d.ts` file directly, so a future swap (e.g. to openapi-fetch's helpers
// alongside the raw types) does not ripple through every call site.
//
// `openapi.d.ts` is regenerated from `api/openapi.yaml` by
// `pnpm run generate:api-ts` (wired into `task generate`); do not edit it
// directly — change the spec instead.
export type { paths, components, operations, webhooks } from "./openapi";
