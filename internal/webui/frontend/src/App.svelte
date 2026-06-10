<script lang="ts">
  import Router from "svelte-spa-router";

  import Dashboard from "./routes/Dashboard.svelte";
  import Loop from "./routes/Loop.svelte";
  import Issue from "./routes/Issue.svelte";
  import Run from "./routes/Run.svelte";
  import Login from "./routes/Login.svelte";
  import Register from "./routes/Register.svelte";
  import Admin from "./routes/Admin.svelte";
  import NotFound from "./routes/NotFound.svelte";

  // svelte-spa-router uses hash-based routing (#/path), so the Go server only
  // ever has to serve index.html for any non-API URL. The route names mirror
  // the pages the htmx UI exposed before it was removed in #255; the pages
  // themselves are stubs for now and will be filled in by follow-up issues
  // in the #254 SPA-rewrite series.
  const routes = {
    "/": Dashboard,
    "/login": Login,
    "/register": Register,
    "/admin/passkeys": Admin,
    "/loops/:loop": Loop,
    "/loops/:loop/issues/:issue": Issue,
    "/loops/:loop/issues/:issue/runs/:run": Run,
    "*": NotFound,
  };
</script>

<main>
  <Router {routes} />
</main>

<style>
  main {
    font-family: system-ui, -apple-system, "Segoe UI", sans-serif;
    max-width: 64rem;
    margin: 0 auto;
    padding: 2rem 1rem;
  }
</style>
