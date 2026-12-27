// Root component template. build.mjs compiles this to render.generated.ts so the
// shipped console can use runtime-only Vue under a strict CSP.
export const template = `
<div class="topbar" v-show="busy || inflight"><div class="topbar-fill"></div></div>
<header>
  <h1>Rollops</h1>
  <span class="sub" v-if="view==='dashboard'">rollout operations · live</span>
  <span class="sub" v-else>{{ ref }}</span>
  <span v-if="inflight" class="livedot" title="rollout in progress">● syncing</span>
  <span class="spacer"></span>
  <button v-if="dashCanSync" class="sync" :disabled="busy" @click="sync">
    <span class="spin" :class="{on:busy}">⟳</span> {{ busy ? 'Syncing…' : 'Sync now' }}
  </button>
  <button v-if="view==='dashboard'" class="bad" :disabled="busy" @click="toggleFreeze">{{ dash.frozen ? '❄ Unfreeze' : '❄ Freeze' }}</button>
</header>
<div v-if="dash.frozen" class="freeze-banner">❄ Rollouts are frozen — all applies are blocked.<span v-if="dash.freezeReason"> ({{ dash.freezeReason }})</span></div>
<main>
  <!-- DASHBOARD -->
  <template v-if="view==='dashboard'">
    <div class="chips" role="group" aria-label="Filter by status">
      <button class="chip" :class="{on:facet==='promoted'}" @click="toggleFacet('promoted')">promoted <b class="ok">{{ dash.counts.promoted||0 }}</b></button>
      <button class="chip" :class="{on:facet==='awaiting'}" @click="toggleFacet('awaiting')">awaiting <b class="warn">{{ dash.counts['awaiting-approval']||0 }}</b></button>
      <button class="chip" :class="{on:facet==='degraded'}" @click="toggleFacet('degraded')">rolled-back <b class="bad">{{ dash.counts['rolled-back']||0 }}</b></button>
          <button class="chip" :class="{on:facet==='active'}" @click="toggleFacet('active')">in-flight <b>{{ (dash.counts.deploying||0)+(dash.counts.paused||0)+(dash.counts.verifying||0) }}</b></button>
      <button class="chip" :class="{on:facet==='drift'}" @click="toggleFacet('drift')">drifted <b :class="hasDrift?'bad':''">{{ driftCount }}</b></button>
    </div>
    <div class="filter">
      <span aria-hidden="true">⌕</span>
      <input ref="filter" v-model="query" placeholder="Filter targets, phases, actors — press /" aria-label="Filter applications" autocomplete="off">
      <button v-if="query" @click="query=''" title="Clear filter" aria-label="Clear filter">×</button>
    </div>

    <h2>Review a plan</h2>
    <form class="filter" @submit.prevent="loadPlan">
      <label for="review-plan">Plan ID</label>
      <input id="review-plan" v-model="planInput" placeholder="pln_…" spellcheck="false" :disabled="busy || planLoading" required>
      <button type="submit" :disabled="busy || planLoading">{{ planLoading ? 'Loading…' : 'Load plan' }}</button>
    </form>
    <p v-if="planError" role="alert">{{ planError }}</p>
    <section v-if="plan" :key="plan.id" class="review-plan" :aria-label="plan.operations[0]?.kind === 'retire' ? 'Workload retirement plan' : plan.operations[0]?.kind === 'relinquish' ? 'Relinquishment plan' : 'Deployment plan'">
      <dl>
        <dt>Plan hash</dt><dd class="mono">{{ plan.hash }}</dd>
        <dt>Release</dt><dd class="mono">{{ plan.releaseId }}</dd>
        <dt>Project</dt><dd class="mono">{{ plan.projectId }}</dd>
        <dt>Environment</dt><dd class="mono">{{ plan.environmentId }} · revision {{ plan.baseRevision }}</dd>
        <dt>Strategy</dt><dd>{{ plan.strategy.replace('STRATEGY_', '').toLowerCase() }}</dd>
        <dt>Requested by</dt><dd>{{ plan.createdBy.id }}</dd>
        <dt>Expires</dt><dd>{{ absTime(plan.expiresAt) }}</dd>
        <template v-if="plan.scheduledFor"><dt>Scheduled for</dt><dd>{{ absTime(plan.scheduledFor) }}</dd></template>
        <template v-if="plan.policy.risk">
          <dt>Risk</dt><dd>{{ plan.policy.risk.level.replace('RISK_LEVEL_', '').toLowerCase() }} · {{ plan.policy.risk.score.toFixed(2) }}</dd>
        </template>
        <template v-if="plan.rollback?.toRelease">
          <dt>Rollback</dt><dd>{{ plan.rollback.toRelease }}{{ plan.rollback.automatic ? ' · automatic' : '' }}</dd>
        </template>
      </dl>
      <p v-if="!plan.policy.allowed" role="status">Policy blocked this plan.</p>
      <ul v-if="plan.policy.reasons.length || plan.policy.requirements.length || plan.policy.risk?.factors.length">
        <li v-for="reason in plan.policy.reasons" :key="reason.code">{{ reason.message }}</li>
        <li v-for="(requirement, i) in plan.policy.requirements" :key="i">
          {{ requirement.detail || requirement.type.replace('REQUIREMENT_TYPE_', '').replaceAll('_', ' ').toLowerCase() }}
          <template v-if="requirement.role"> · {{ requirement.count }} × {{ requirement.role }}</template>
        </li>
        <li v-for="factor in plan.policy.risk?.factors || []" :key="factor.code">{{ factor.message }}</li>
      </ul>
      <template v-for="group in [{ label: 'Planned operations', items: plan.operations }, { label: 'Rollback operations', items: plan.rollback?.operations || [] }]" :key="group.label">
        <template v-if="group.items.length">
          <h3>{{ group.label }}</h3>
          <details v-for="op in group.items" :key="op.id" open>
            <summary>{{ op.target }} · {{ op.summary || op.kind }}{{ op.reversible ? ' · reversible' : '' }}</summary>
            <p v-if="op.dependencies.length">Depends on {{ op.dependencies.join(', ') }}</p>
            <table v-if="op.changes.length" class="activity-table">
              <thead><tr><th>Field</th><th>Current</th><th>Planned</th></tr></thead>
              <tbody>
                <tr v-for="change in op.changes" :key="change.path">
                  <td class="mono">{{ change.path }}</td>
                  <td v-if="change.sensitive" colspan="2">Redacted</td>
                  <template v-else><td class="mono">{{ change.from }}</td><td class="mono">{{ change.to }}</td></template>
                </tr>
              </tbody>
            </table>
          </details>
        </template>
      </template>
      <template v-if="plan.operations[0]?.kind === 'retire'">
        <p v-if="retirement?.completedAt" role="status">Retirement completed {{ absTime(retirement.completedAt) }}.</p>
        <p v-else-if="retirement" role="status">Retirement pending since {{ absTime(retirement.admittedAt) }}.</p>
        <p v-if="retirementError" role="alert">{{ retirementError }}</p>
        <div v-if="plan.policy.allowed && !retirement?.completedAt" class="actions">
          <button type="button" class="bad" :disabled="busy || planLoading" @click="executeRetirement">
            {{ retirement ? 'Resume retirement' : 'Execute approved retirement' }}
          </button>
          <button v-if="retirement" type="button" :disabled="busy || planLoading"
            @click="planRetirement(retirement.deploymentId, retirement.planId)">Plan replacement for review</button>
        </div>
        <form v-if="retirement?.completedAt" class="filter review-actions" @submit.prevent="planReactivation">
          <label for="reactivation-release">Release ID</label>
          <input id="reactivation-release" v-model="reactivationRelease" :placeholder="plan.releaseId" :disabled="busy || planLoading">
          <button type="submit" :disabled="busy || planLoading">Plan reactivation</button>
        </form>
      </template>
      <template v-if="plan.operations[0]?.kind === 'relinquish'">
        <p v-if="retirement?.completedAt" role="status">Relinquished {{ absTime(retirement.completedAt) }}: RollOps no longer manages this target, and nothing on the target was changed.</p>
        <p v-else role="note">Executing this plan stops RollOps managing the target and leaves it running as it is.</p>
        <p v-if="retirementError" role="alert">{{ retirementError }}</p>
        <div v-if="plan.policy.allowed && !retirement?.completedAt" class="actions">
          <button type="button" :disabled="busy || planLoading" @click="executeRelinquishment">Execute approved relinquishment</button>
        </div>
        <form v-if="retirement?.completedAt" class="filter review-actions" @submit.prevent="planReactivation">
          <label for="reactivation-release">Release ID</label>
          <input id="reactivation-release" v-model="reactivationRelease" :placeholder="plan.releaseId" :disabled="busy || planLoading">
          <button type="submit" :disabled="busy || planLoading">Plan reactivation</button>
        </form>
      </template>
      <template v-if="plan.policy.allowed && plan.reactivatesRetirementPlanId">
        <p v-if="reactivationAdmitted" role="status">Reactivation deployment admitted.</p>
        <button v-else type="button" class="ok" :disabled="busy || planLoading" @click="executeReactivation">
          Deploy and reactivate
        </button>
      </template>
      <p v-if="reviewDecision" role="status">{{ reviewDecision }}</p>
      <div v-else-if="plan.policy.allowed && !retirement" class="filter review-actions">
        <label for="review-reason">Reason (required to reject)</label>
        <input id="review-reason" v-model="reviewReason" :disabled="busy">
        <button class="ok" :disabled="busy" @click="reviewPlan(true)">Approve this plan</button>
        <button class="bad" :disabled="busy || !reviewReason.trim()" @click="reviewPlan(false)">Reject this plan</button>
      </div>
    </section>

    <template v-if="attention.length">
      <h2>Attention <span class="badge drift">{{ attention.length }}</span></h2>
      <div class="attention">
        <div v-for="a in attention" :key="a.key" class="attention-item" :class="'att-'+a.kind">
          <button class="att-main" @click="open(a.target)">
            <span class="att-kind">{{ a.kind }}</span>
            <span class="att-target">{{ a.target }}</span>
            <span :class="cls(a.phase)">{{ a.phase }}</span>
            <span v-if="a.by" class="mono">{{ a.by }}</span>
            <span v-if="a.hold" class="att-hold">{{ a.hold }}</span>
          </button>
          <span v-if="a.kind==='active' && a.rolloutID?.startsWith('dep_') && (a.phase==='deploying' || a.phase==='paused')" class="att-actions">
            <button v-if="a.phase==='deploying'" :disabled="busy" @click="pause(a.rolloutID)">Pause canary</button>
            <button v-if="a.phase==='paused'" :disabled="busy" @click="resume(a.rolloutID)">Resume deployment</button>
            <button v-if="a.rolloutID.startsWith('dep_')" class="bad" :disabled="busy" @click="cancel(a.rolloutID)">Cancel deployment</button>
          </span>
          <span v-else-if="a.kind==='drift'" class="att-actions">
            <button v-if="dashCanSync" class="sync" :disabled="busy" @click="sync">Sync</button>
            <button @click="open(a.target)">Open</button>
          </span>
          <span v-else class="att-actions">
            <button @click="open(a.target)">Open</button>
          </span>
        </div>
      </div>
    </template>

    <h2>Applications <span v-if="hasDrift" class="badge drift">drift detected</span></h2>
    <table v-if="filteredApps.length" class="apps-table">
      <thead><tr><th>Application</th><th>Health</th><th>Sync</th><th>Phase</th><th>Operational risk</th><th>Desired</th><th>Observed</th><th>Last actor</th><th>Updated</th></tr></thead>
      <tbody>
        <tr v-for="a in filteredApps" :key="a.target" class="click" @click="open(a.target)">
          <td>
            <div class="app-name">{{ a.target }}</div>
            <div class="app-meta"><span v-if="a.strategy">{{ a.strategy }}</span><span v-if="a.rolloutID" class="mono">{{ a.rolloutID }}</span></div>
          </td>
          <td><span :class="healthClass(a.health)"><span class="dot" :class="hue(a.health)"></span>{{ a.health }}</span></td>
          <td><span class="badge" :class="a.sync==='Synced'?'sync':a.sync==='Awaiting'?'':'drift'" :title="(a.sync==='Unobserved'?'No recent check: no watch covers it, or checking it fails. ':a.sync==='Awaiting'?'Settled; its first check is still due. ':'')+(a.observedAt?'Last checked '+ago(a.observedAt)+'.':'Not checked since it settled.')">{{ a.sync }}</span><span v-if="a.sync==='OutOfSync' && a.observedAt" class="sub"> checked {{ ago(a.observedAt) }}</span></td>
          <td>
            <span :class="cls(a.phase)">{{ a.phase }}</span>
            <span v-if="a.active && a.stepTotal" class="step-mini mono" :title="a.strategy+' step '+a.stepIndex+'/'+a.stepTotal+' at '+a.stepWeight+'%'">{{ a.stepIndex }}/{{ a.stepTotal }} · {{ a.stepWeight }}%</span>
          </td>
          <td><span :class="riskClass(a.risk)" :title="a.riskScore>0 ? 'risk score '+a.riskScore.toFixed(2)+' (blast-radius)' : 'situational (risk gate off)'">{{ a.risk }}<span v-if="a.riskScore>0" class="risk-score">{{ a.riskScore.toFixed(2) }}</span></span></td>
          <td class="mono">{{ short(a.desired) }}</td>
          <td class="mono">{{ short(a.observed) }}</td>
          <td><span v-if="a.by" class="actor" :title="a.byKind || 'actor'"><span class="actor-ic" aria-hidden="true">{{ actorIcon(a.byKind) }}</span><span class="mono">{{ actorName(a.by) }}</span></span></td>
          <td class="mono" :title="absTime(a.at)">{{ ago(a.at) }}</td>
        </tr>
      </tbody>
    </table>
    <div v-else class="empty">{{ apps.length ? 'No applications match the filter.' : 'No applications yet.' }}</div>

    <template v-if="dash.schedules.length">
      <h2>Scheduled deployments</h2>
      <table class="activity-table">
        <thead><tr><th>Deployment</th><th>Target</th><th>Reviewed start</th><th></th></tr></thead>
        <tbody>
          <tr v-for="deployment in dash.schedules" :key="deployment.id">
            <td class="mono">{{ deployment.id }}</td>
            <td>{{ deployment.target }}</td>
            <td><time :datetime="deployment.scheduledFor" :title="deployment.scheduledFor">{{ absTime(deployment.scheduledFor) }}</time></td>
            <td><button v-if="deployment.canCancel" class="bad" :disabled="busy" @click="cancel(deployment.id)">Cancel deployment</button></td>
          </tr>
        </tbody>
      </table>
    </template>

    <h2>Activity</h2>
    <table v-if="filteredRollouts.length" class="activity-table">
      <thead><tr><th>Rollout</th><th>Target</th><th>Phase</th><th>Strategy</th><th>By</th><th>When</th></tr></thead>
      <tbody>
        <tr v-for="r in filteredRollouts" :key="r.id" class="click" @click="open(r.target)">
          <td class="mono">{{ r.id }}</td>
          <td>{{ r.target }}</td>
          <td><span :class="cls(r.phase)">{{ r.phase }}</span></td>
          <td>{{ r.strategy }}</td>
          <td><span class="actor" :title="r.byKind || 'actor'"><span class="actor-ic" aria-hidden="true">{{ actorIcon(r.byKind) }}</span><span class="mono">{{ actorName(r.by) }}</span></span></td>
          <td class="mono" :title="absTime(r.at)">{{ ago(r.at) }}</td>
        </tr>
      </tbody>
    </table>
    <div v-else class="empty">{{ dash.rollouts.length ? 'No rollouts match the filter.' : 'No rollouts yet.' }}</div>
  </template>

  <!-- DETAIL -->
  <template v-else>
    <div v-if="!detail" class="empty">loading…</div>
    <template v-else>
      <div class="statusbar">
        <a class="crumb" @click="back">← Applications</a>
        <div class="stat"><div class="sl">{{ detail.rollout.id.startsWith('dep_') ? 'Deployment' : 'Rollout' }}</div><div class="sv mono" :title="detail.rollout.id">{{ detail.rollout.id }}</div></div>
        <div class="stat"><div class="sl">Phase</div><div class="sv"><span :class="cls(detail.rollout.phase)">{{ detail.rollout.phase }}</span></div></div>
        <div class="stat"><div class="sl">Sync</div><div class="sv"><span class="badge" :class="synced?'sync':detailSync==='Awaiting'?'':'drift'">{{ detailSync }}</span></div></div>
        <div class="stat"><div class="sl">Strategy</div><div class="sv">{{ detail.rollout.strategy }} <span class="gitsrc" title="Strategy is desired state — defined in the rollout config in Git. To change it, edit the config and Sync. (GitOps: Git is the source of truth.)">⌥ from Git</span></div></div>
        <div class="stat"><div class="sl">Desired</div><div class="sv mono">{{ short(detail.rollout.desired) }}</div></div>
        <div class="stat" v-if="detail.rollout.risk>0"><div class="sl">Risk</div><div class="sv"><span :class="riskClass(riskOf(detail.rollout.risk))" :title="'blast-radius score'">{{ riskOf(detail.rollout.risk) }} {{ detail.rollout.risk.toFixed(2) }}</span></div></div>
        <div class="stat" v-if="detail.rollout.at"><div class="sl">Updated</div><div class="sv mono" :title="absTime(detail.rollout.at)">{{ ago(detail.rollout.at) }}</div></div>
        <span class="spacer"></span>
        <div class="actions">
          <template v-if="detail.rollout.id.startsWith('dep_')">
          <button v-if="/^(verifying|promoted)$/.test(detail.rollout.phase)" :disabled="busy" @click="verify(detail.rollout.id)">Verify deployment</button>
          <button v-if="detail.rollout.phase==='promoted'" :disabled="busy || planLoading" @click="planRetirement(detail.rollout.id)">Plan retirement</button>
          <button v-if="detail.rollout.phase==='promoted'" :disabled="busy || planLoading" @click="planRelinquishment(detail.rollout.id)">Plan relinquishment</button>
          <button v-if="detail.rollout.phase==='verifying'" class="ok" :disabled="busy" @click="promote(detail.rollout.id)">✓ Promote</button>
          <button v-if="detail.rollout.phase==='deploying'" :disabled="busy" @click="pause(detail.rollout.id)">Pause canary</button>
          <button v-if="detail.rollout.phase==='paused'" :disabled="busy" @click="resume(detail.rollout.id)">Resume deployment</button>
          <button v-if="/^(deploying|paused|verifying|rolling-back)$/.test(detail.rollout.phase)" class="bad" :disabled="busy" @click="cancel(detail.rollout.id)">Cancel deployment</button>
          <button class="bad" :disabled="busy" @click="rollback(ref, detail.rollout.id)">{{ detail.rollout.phase === 'rolling-back' ? 'Retry rollback' : '↩ Rollback' }}</button>
          </template>
          <span class="vsplit"></span>
          <button :class="{active:mode==='graph'}" @click="mode='graph'" title="Tree view">⤳</button>
          <button :class="{active:mode==='list'}" @click="mode='list'" title="List view">≣</button>
        </div>
      </div>

      <p v-if="verification?.deploymentId===detail.rollout.id" role="status">
        Verification {{ verification.verdict.replace('VERDICT_', '').toLowerCase() }}
        <span class="mono">{{ verification.id }}</span>
      </p>

      <div v-if="steps.length" class="stepbar" :title="detail.rollout.strategy+' — '+detail.rollout.stepIndex+'/'+detail.rollout.stepTotal+' steps, '+detail.rollout.stepWeight+'% traffic'">
        <span class="stepbar-label">{{ detail.rollout.strategy }} steps</span>
        <span v-for="s in steps" :key="s.n" class="step" :class="s.state"></span>
        <span class="stepbar-meta mono">{{ detail.rollout.stepIndex }}/{{ detail.rollout.stepTotal }} · {{ detail.rollout.stepWeight }}%</span>
      </div>

      <div class="summary-grid">
        <div class="summary-card">
          <div class="sl">Desired from Git</div>
          <div class="sv mono">{{ short(detail.rollout.desired) || 'none' }}</div>
          <div class="hint">{{ detail.rollout.strategy }} strategy</div>
        </div>
        <div class="summary-card">
          <div class="sl">Observed live</div>
          <div class="sv"><span class="badge" :class="synced?'sync':'drift'">{{ synced?'matches Git':'drifted' }}</span></div>
          <div class="hint">{{ detail.resources.length }} resources reported</div>
        </div>
        <div class="summary-card">
          <div class="sl">Runtime state</div>
          <div class="sv"><span :class="cls(detail.rollout.phase)">{{ detail.rollout.phase }}</span></div>
          <div class="hint mono">{{ detail.rollout.id }}</div>
        </div>
        <div class="summary-card">
          <div class="sl">Operator action</div>
          <div class="sv">{{ !detail.rollout.id.startsWith('dep_') ? 'Saved rollout' : (/^(deploying|paused|verifying|rolling-back)$/.test(detail.rollout.phase) ? 'Deployment in progress' : (synced ? 'No action' : 'Sync or rollback')) }}</div>
          <div class="hint">RBAC-checked operation surface</div>
        </div>
      </div>

      <!-- GRAPH -->
      <div v-if="mode==='graph'" class="canvas" ref="canvas">
        <div class="zoom">
          <button @click.stop="zoomBy(1.2)">+</button>
          <button @click.stop="zoomBy(0.83)">−</button>
          <button @click.stop="zoomFit" title="Reset">⊡</button>
          <span class="zlevel">{{ Math.round(zt.k*100) }}%</span>
        </div>
        <div class="viewport" :style="{transform:'translate('+zt.x+'px,'+zt.y+'px) scale('+zt.k+')'}">
          <svg class="edges" :width="graph.w" :height="graph.h">
            <path v-for="e in graph.edges" :key="e.id" :d="e.d" :class="{hot:e.hot}" />
          </svg>
          <div v-for="n in graph.nodes" :key="n.id" class="gnode" :class="[{sel:sel===n.id}]"
               :style="{left:n.x+'px', top:n.y+'px'}" @mousedown.stop @click.stop="pick(n.id)">
            <span class="gicon" :class="n.hue">{{ icon(n.kind) }}</span>
            <div class="gbody">
              <div class="gkind">{{ n.kind }}</div>
              <div class="gname mono">{{ n.name }}</div>
            </div>
            <span class="heart" :class="n.hue">♥</span>
          </div>
        </div>
        <div class="ghint">drag to pan · +/− to zoom · click a node</div>
      </div>

      <!-- LIST -->
      <template v-else>
        <h2>Live resources</h2>
        <table v-if="roots().length">
          <thead><tr><th>Kind</th><th>Name</th><th>Namespace</th><th>Status</th></tr></thead>
          <tbody>
            <template v-for="root in roots()" :key="root.name">
              <tr :class="{click: children(root.name).length}" @click="toggle(root.name)">
                <td><span class="caret" v-if="children(root.name).length">{{ expanded[root.name] ? '▾' : '▸' }}</span><span class="caret" v-else></span>{{ root.kind }}</td>
                <td class="mono">{{ root.name }}</td>
                <td class="mono">{{ root.namespace }}</td>
                <td><span class="dot" :class="hue(root.status)"></span>{{ root.status }}</td>
              </tr>
              <tr v-for="c in children(root.name)" v-show="expanded[root.name]" :key="c.name" class="child">
                <td><span class="tw">└─</span>{{ c.kind }}</td>
                <td class="mono">{{ c.name }}</td>
                <td class="mono">{{ c.namespace }}</td>
                <td><span class="dot" :class="hue(c.status)"></span>{{ c.status }}</td>
              </tr>
            </template>
          </tbody>
        </table>
        <div v-else class="note">No live resources (target may not support inspection).</div>
      </template>

      <div class="cols">
        <div>
          <h2>Diff (desired → live)</h2>
          <pre v-if="detail.diff" class="diff"><span v-for="(l,i) in diffLines" :key="i" class="dl" :class="l.c">{{ l.t }}
</span></pre>
          <div v-else class="note">{{ detail.diffNote || 'no changes — live matches desired' }}</div>
        </div>
        <div>
          <h2>Timeline</h2>
          <div v-if="detail.history.length" class="timeline">
            <div v-for="(h,i) in detail.history" :key="i" class="event">
              <span class="event-dot" :class="hue(h.phase)"></span>
              <div class="event-body">
                <div><span :class="cls(h.phase)">{{ h.phase }}</span> <span class="mono">{{ h.rollout }}</span></div>
                <div class="event-meta"><span class="mono" :title="absTime(h.at)">{{ ago(h.at) }}</span><span class="actor" :title="h.byKind || 'actor'"><span class="actor-ic" aria-hidden="true">{{ actorIcon(h.byKind) }}</span><span class="mono">{{ actorName(h.by) }}</span></span></div>
              </div>
            </div>
          </div>
          <div v-else class="note">No history.</div>
        </div>
      </div>
    </template>
  </template>

  <div v-if="toast" class="toast" :class="{err:toastErr}" role="status" aria-live="polite">{{ toast }}</div>
  <div v-if="authFailed" class="stale" role="alert">⚠ unauthorized — sign in again (reload the page) to resume live updates</div>
  <div v-else-if="failures>2 && loadedOnce" class="stale" role="alert">⚠ live updates unavailable — showing last known state</div>
  <div v-else-if="failures>2" class="stale" role="alert">⚠ can't reach the server — nothing loaded yet</div>

  <div v-if="confirmTarget" class="modal-back" @click.self="confirmTarget=''">
    <div class="modal" role="dialog" aria-modal="true" aria-label="Confirm rollback">
      <h3>Roll back {{ confirmTarget }}?</h3>
      <p>The target returns to its previous desired state. The change is recorded in history and audit.</p>
      <div class="modal-actions">
        <button @click="confirmTarget=''">Cancel</button>
        <button class="bad" :disabled="busy" @click="confirmRollback">↩ Roll back</button>
      </div>
    </div>
  </div>
</main>
`;
