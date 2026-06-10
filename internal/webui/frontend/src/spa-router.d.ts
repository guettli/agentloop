// svelte-spa-router ships its own types but does not yet declare them for the
// Svelte 5 `Component` shape. Re-declare a minimal surface here so the SPA
// shell compiles under `svelte-check` without leaning on `any`.
declare module "svelte-spa-router" {
  import type { Component } from "svelte";

  export type RouteDefinition = Record<string, Component>;

  interface RouterProps {
    routes: RouteDefinition;
  }

  const Router: Component<RouterProps>;
  export default Router;
}
