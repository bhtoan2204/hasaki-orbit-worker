import { test } from "node:test";
import assert from "node:assert/strict";
import { evaluate, reachableIds } from "./govulncheck-gate.ts";

test("govulncheck gate: only called vulnerabilities count, allowlisted ones pass", () => {
  const stream = [
    '{"config":{"protocol_version":"v1.0.0"}}',
    '{"osv":{"id":"GO-1"}}',
    '{"finding":{"osv":"GO-1","trace":[{"module":"m","package":"p"}]}}',
    '{"finding":{"osv":"GO-2","trace":[{"module":"m","package":"p","function":"F"}]}}',
    '{"finding":{"osv":"GO-3","trace":[{"module":"m","function":"G"}]}}',
  ].join("\n");
  assert.deepEqual(reachableIds(stream), ["GO-2", "GO-3"]);
  const allow = [
    { id: "GO-2", reason: "r", expires: "2027-01-01" },
    { id: "GO-9", reason: "r", expires: "2026-01-01" },
  ];
  assert.deepEqual(evaluate(["GO-2", "GO-3"], allow, "2026-11-26"), {
    failures: ["GO-3"],
    expired: ["GO-9"],
    stale: ["GO-9"],
  });
});
