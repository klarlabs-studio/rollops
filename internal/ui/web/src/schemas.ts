// Zod schemas mirror the Go JSON API (internal/ui/ui.go). They validate every
// response at the boundary, so a backend shape change surfaces as a clear parse
// error instead of silent `undefined`s deep in the view. Types are inferred from
// the schemas — single source of truth.
import { z } from 'zod';

// Go marshals a nil slice as JSON `null`; coerce null/undefined to [].
const list = <T extends z.ZodTypeAny>(item: T) =>
  z
    .array(item)
    .nullish()
    .transform((v) => v ?? []);

export const DriftSchema = z.object({
  target: z.string(),
  phase: z.string(),
  desired: z.string(),
  observed: z.string(),
  drifted: z.boolean(),
  // in_sync | drifted | awaiting_observation | unobserved; empty in flight (#353).
  observation: z.string().nullish().transform((v) => v ?? ''),
  settledAt: z.string().nullish().transform((v) => v ?? ''),
  // When the counted watch check started; empty when none counts.
  observedAt: z.string().nullish().transform((v) => v ?? ''),
});

export const RolloutSchema = z.object({
  id: z.string(),
  target: z.string(),
  phase: z.string(),
  strategy: z.string(),
  by: z.string(),
  byKind: z.string().nullish().transform((v) => v ?? ''),
  risk: z.number().nullish().transform((v) => v ?? 0),
  at: z.string().nullish().transform((v) => v ?? ''),
  stepIndex: z.number().nullish().transform((v) => v ?? 0),
  stepTotal: z.number().nullish().transform((v) => v ?? 0),
  stepWeight: z.number().nullish().transform((v) => v ?? 0),
  // Why a paused canary holds and until when (ADR-0011 item 2).
  hold: z.string().nullish().transform((v) => v ?? ''),
});

export const DashboardSchema = z.object({
  schedules: list(z.object({
    id: z.string(),
    target: z.string(),
    scheduledFor: z.string(),
    canCancel: z.boolean(),
  })),
  counts: z.record(z.string(), z.number()).nullish().transform((v) => v ?? {}),
  drift: list(DriftSchema),
  rollouts: list(RolloutSchema),
  canSync: z.boolean().nullish().transform((v) => v ?? false),
  frozen: z.boolean().nullish().transform((v) => v ?? false),
  freezeReason: z.string().nullish().transform((v) => v ?? ''),
});

const PlannedOperationSchema = z.object({
  id: z.string(),
  target: z.string(),
  kind: z.string(),
  summary: z.string(),
  reversible: z.boolean(),
  dependencies: list(z.string()),
  changes: list(z.object({ path: z.string(), from: z.string(), to: z.string(), sensitive: z.boolean() })),
});

export const PlanSchema = z.object({
  id: z.string(),
  projectId: z.string(),
  environmentId: z.string(),
  releaseId: z.string(),
  baseRevision: z.string(),
  strategy: z.string(),
  hash: z.string(),
  createdBy: z.object({ id: z.string() }),
  expiresAt: z.string(),
  scheduledFor: z.string().optional(),
  reactivatesRetirementPlanId: z.string().optional(),
  operations: list(PlannedOperationSchema),
  policy: z.object({
    allowed: z.boolean(),
    requirements: list(z.object({ type: z.string(), role: z.string(), count: z.number(), detail: z.string() })),
    reasons: list(z.object({ code: z.string(), message: z.string() })),
    risk: z.object({
      level: z.string(),
      score: z.number(),
      factors: list(z.object({ code: z.string(), message: z.string() })),
    }).optional(),
  }),
  rollback: z.object({
    toRelease: z.string(),
    automatic: z.boolean(),
    operations: list(PlannedOperationSchema),
  }).optional(),
});

export const RetirementSchema = z.object({
  planId: z.string(),
  deploymentId: z.string(),
  admittedAt: z.string(),
  completedAt: z.string().optional(),
  // How management ended: 'retire' deletes, 'relinquish' leaves the target as it is.
  ending: z.string().optional(),
});

export type Retirement = z.infer<typeof RetirementSchema>;

export const VerifyResponseSchema = z.object({
  run: z.object({ id: z.string(), deploymentId: z.string(), verdict: z.string() }),
});

export type VerificationRun = z.infer<typeof VerifyResponseSchema>['run'];

export const ResourceSchema = z.object({
  kind: z.string(),
  name: z.string(),
  namespace: z.string(),
  status: z.string(),
  parent: z.string(),
});

export const HistorySchema = z.object({
  at: z.string(),
  phase: z.string(),
  rollout: z.string(),
  by: z.string(),
  byKind: z.string().nullish().transform((v) => v ?? ''),
});

export const TargetSchema = z.object({
  ref: z.string(),
  rollout: z.object({
    id: z.string(),
    phase: z.string(),
    strategy: z.string(),
    desired: z.string(),
    risk: z.number().nullish().transform((v) => v ?? 0),
    at: z.string().nullish().transform((v) => v ?? ''),
    stepIndex: z.number().nullish().transform((v) => v ?? 0),
    stepTotal: z.number().nullish().transform((v) => v ?? 0),
    stepWeight: z.number().nullish().transform((v) => v ?? 0),
  }),
  diff: z.string().nullish().transform((v) => v ?? ''),
  diffNote: z.string().nullish().transform((v) => v ?? ''),
  resources: list(ResourceSchema),
  history: list(HistorySchema),
  awaiting: z.boolean().nullish().transform((v) => v ?? false),
  drifted: z.boolean().nullish().transform((v) => v ?? false),
  observation: z.string().nullish().transform((v) => v ?? ''),
  canSync: z.boolean().nullish().transform((v) => v ?? false),
});

export type Drift = z.infer<typeof DriftSchema>;
export type Rollout = z.infer<typeof RolloutSchema>;
export type Dashboard = z.infer<typeof DashboardSchema>;
export type Plan = z.infer<typeof PlanSchema>;
export type Resource = z.infer<typeof ResourceSchema>;
export type History = z.infer<typeof HistorySchema>;
export type Target = z.infer<typeof TargetSchema>;

// GraphNode / GraphEdge are derived client-side for the ArgoCD-style DAG.
export interface GraphNode {
  id: string;
  kind: string;
  name: string;
  ns?: string;
  status: string;
  hue: Hue;
  parent?: string;
  col: number;
  row: number;
  x: number;
  y: number;
}
export interface GraphEdge {
  id: string;
  d: string;
  hot: boolean;
}
export type Hue = 'up' | 'warn' | 'down';
