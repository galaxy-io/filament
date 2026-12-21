# Screens

The shells Filament has and the rules a screen inside one follows. Reuse a shell before building a frame. Every screen is one of these shapes.

| You are building | Shell | Reference screen |
|---|---|---|
| A top-level list (one row or card per entity, search, a primary "New X") | `PageLayout` with `header`, `actions` and a `ListSearch` `toolbar` | `pages/pipelines/PipelinesPage.tsx`, `pages/connections/ConnectionsPage.tsx` |
| The landing dashboard | `PageLayout` with the wordmark as `header`, `actions` and a failures `Alert isBanner`, then a `ScrollArea` of a flat band of three tiles, a block of `Widget`s sized by the paged run wall, and the History table | `pages/observability/ObservabilityPage.tsx`, see [dashboards.md](./dashboards.md) |
| An entity with sub-pages | `PageLayout` with a node `header`, `actions`, `banner` and `tabs`, children in the `Outlet` | `pages/pipelines/PipelinePage.tsx` and its canvas, history and settings children |
| A settings surface for one entity | a `ScrollArea` of collapsible `Widget` sections, each with its own Save | `pages/pipelines/PipelineSettingsPage.tsx` |
| Details of an item while the list stays visible | DLS `Drawer` opened by a search param | `pages/connections/components/drawer/ConnectionDrawer.tsx` |
| A task the user must finish or abandon | DLS `Modal` opened by a `Flow` param | `pages/connections/components/edit/EditConnectionModal.tsx`, `pages/pipelines/components/create/CreatePipelineModal.tsx` |
| A yes/no before an action | `useConfirm` + DLS `ConfirmDialog` | `ConnectionDrawer.tsx`, `pages/pipelines/settings/PipelineSettingsPageDanger.tsx` |
| Anything not found | a red `ErrorLayout` with RouterLink buttons | `pages/NotFoundPage.tsx`, `pages/pipelines/PipelineNotFoundPage.tsx` |

## The frame

`FilamentLayout` renders `MainLayout`, which is DLS `AppFrame`. The frame is flat, with no island, gutter, border or radius. `AppFrame` draws a fixed 240px sidebar column, a vertical divider and the content column.

`MainLayoutSidebar` is a DLS `SidebarNav` with `hasDividers={false}`, `ariaLabel` "Filament", one item per `FilamentNavItem` (`module/nav.ts` maps each to a label, icon, path and keywords), and a footer with the host's `sidebarFooter` above DLS `PoweredBy`. A new top-level destination is one `FilamentNavItem` member with an entry in each map, a `FilamentPath`, a `*RouteOptions` and its route files.

Every page renders DLS `PageLayout`. A string `header` renders the `h1`. The 64px header row holds `header` on the left and `actions` on the right, then a divider, then `banner`, `tabs` and the `toolbar` row, then `main` (`BASE`, `overflow: hidden`). A page that scrolls wraps its body in `ScrollArea`.

## List page

```tsx
return (
  <PageLayout
    header="Pipelines"
    actions={<Button label={PIPELINE_CREATE_TITLE} icon={PlusIcon} variant={ButtonVariant.PRIMARY} onClick={handleNewPipeline} />}
    toolbar={<ListSearch placeholder="Search pipelines" />}
  >
    {renderContent()}
  </PageLayout>
);
```

- **`ListSearch` owns the search box.** Its `placeholder` is also the accessible name, so pass it without the ellipsis and the box adds one. It reads `q`, debounces `LIST_SEARCH_DEBOUNCE_MS` and writes it back with `replace: true`. The server filters by `q`. The route has no `remountDeps`, so the box keeps focus while the list reloads.
- **Keys.** `ListSearch` binds `/` through `SearchInput` `hotKeys` and `shouldBindHotKey`. The `PRIMARY` "New X" button binds `C` the same way on `Button`. Rows open with `↵` through `InfiniteTable` `onRowClick`, which brings arrow-key row focus. See [product.md](./product.md#keyboard).
- **Two empty states.** Nothing at all and no search shows the feature's first-run graphic with a `LARGE` primary button and a `DocsLink`. Nothing matching a search shows `EmptyLayout icon={MagnifyingGlassIcon}` with "No pipelines match your search".
- **Table or grid.** Entities with many scannable columns are an `InfiniteTable`. Entities that are mostly a tile and a name are a `Grid` of cards (`columns={`repeat(auto-fill, minmax(${MIN}px, 1fr))`}`) in a `ScrollArea`, paged by DLS `useEndReached`.
- **Row click opens the entity.** It navigates to the detail page or writes the entity's id into the drawer param. Row actions are `MenuItem`s in a presentational `*TableRowActions` that takes `onX(row)` callbacks. The table owns the mutations.
- **Sorting is URL state.** `createTableSorting` and `createTableSortSearch` (`utils/sort.ts`) map column ids to the proto `SortBy` through the table's `*_SORT_BY_TO_COLUMN_ID_MAP`. The default sort is written as `undefined`.

### Table rules

- Columns are a module-level `TableColumn<Row>[]` when static, or a `createXColumns(deps)` factory in `useMemo` when they depend on data. Widths are constants in the folder's `constants.ts`.
- Cells are `Text size={TextSize.BODY_SM} lineClamp={1}`. Numbers, ids and durations add `family={FontFamily.MONO}` and the column aligns right. A missing value is DLS `EMPTY_VALUE`.
- A cell with its own logic is its own component in `columns/`.
- Pass `getRowId`, `ariaLabel`, and `isRowHeader` on the naming column. `canSort` only where the server sorts.
- A bounded table sits in `Flex direction={COLUMN} grow={1} basis={0} minHeight={0}` and never scrolls the page. `isLoading={isFetchingNextPage}` and `onEndReached` page in.
- Expanded rows are URL state (`?runId=`), and the expanded component fetches its own entity.
- A nested table with no header row uses `hasHeader={false}`, which keeps the header for screen readers.

## Entity page with tabs

`PipelinePage` reads `usePipelineParams`, suspends on `GetPipeline`, throws `notFound()` when the pipeline is missing, and renders `PageLayout` inside the canvas provider. Its header pieces live in `pages/pipelines/components/header/`.

- The heading starts with an icon-only `TERTIARY` back button, `ArrowLeftIcon`, `ariaLabel` and `tooltip` "All pipelines", `href={createFilamentHref(FilamentPath.PIPELINES)}`, `as={RouterLink}`.
- The pipeline name (the `h1`) and its description are DLS `EditableText`. A commit (Enter or blur) saves through `useUpdatePipelineMutation` with the other field unchanged. An empty name toasts the validation message and reverts. The General settings section is keyed on name and description so it re-seeds after an inline edit.
- `tabs` are DLS `Tabs` whose items link to `FilamentPath` children.
- `banner` is one `Alert` at a time. Version previews take priority, followed by a warning with the pending table count and Review changes action. Otherwise a scheduled pipeline shows `Alert color="yellow"` with the next run.
- The children render in the `Outlet` and fill `main`.

## Settings sections

```tsx
<ScrollArea>
  <Flex alignItems={AlignItems.STRETCH} direction={FlexDirection.COLUMN} gap={12} padding={16} minWidth={400} maxWidth={640}>
    <PipelineSettingsPageGeneral />
    <PipelineSettingsPageSchedule />
    <PipelineSettingsPageNotifications />
    <PipelineSettingsPageAdvanced />
    <PipelineSettingsPageDanger />
  </Flex>
</ScrollArea>
```

- **The page composes flat sections.** Each section fetches the entity itself and returns `null` when it does not apply.
- **A section is a collapsible `Widget`**, `gap={12}` between widgets, all the same size. Only General starts open. A section that holds optional config starts open only when that config is in use (Schedule when the saved schedule is on, Notifications when a notifier exists), so it reads from data the page already suspended on. The create wizard's delivery step uses the same column of sections, starting with one section per connection, the source first and then each sink, all open by default. The header is the `ConnectorTile` and the name, with a small `ConnectionKindChip` in `actions` so it trails just before the caret. The body starts with a sink's write mode, then the connector's options. A source with no options has nothing to open, so it renders as a flush, header-height row with the chip and a caret-wide spacer, because a non-collapsible `Widget` always draws a body. Schedule, Notifiers and Worker configuration follow.
- **Every section has local state applied by one Save.** Toggles included. No immediate-action RPCs on a settings page. Cancel is `SECONDARY` and disabled unless dirty, Save is `PRIMARY` with `isDisabled={!canSave}` and `isLoading`. See [forms.md](./forms.md).
- **Fields are always visible.** No "Add X" step for cheap config.
- **The danger zone** is a plain `Widget` with a space-between row, a title over a `BODY_SM` `SECONDARY` description, and an `ERROR` button with `TrashIcon`. It confirms through `useConfirm` and `ConfirmDialog` with `confirmValue` set to the entity's name and `isMatch={isPipelineNameMatch}` so a typed `->` matches the shown `→`.

## Drawer

- Opened by `?connectionId=` and rendered by `FilamentLayout`. It takes `connectionId`, `isOpen` and `onClose` as props and reads no search params. See [routing.md](./routing.md).
- Pass `hasDividers` so a hairline separates the title row from the scrolling body. DLS 2.10 defaults it to off.
- `renderContent()` checks `isError` (an `ErrorLayout` with a Close button), then a missing entity (`PendingLayout`), then the content.
- Actions on the thing the drawer shows go in `actions` as a ⋯ `Menu`, Delete last and red. A read-only drawer has no footer.
- Body blocks, shared with the canvas panel. `KeyValueList` with `KeyValueListRow`s (label on the left, a node on the right, hairline separators), a collapsible section `Widget` with a count `Chip` in `actions` (the chip hides a zero count) and `EmptyLayout size={EmptyLayoutSize.SMALL}` when empty, and a JSON section around `CodeBlock`.
- A related-entities list inside a drawer is a stack of compact `PipelineCard` rows, not a table.

## Schema resolution

Configuration offers Review new tables once per source and destination pair. All unselected tables require review when enabled. Existing pattern rules can be removed. Approving a match adds a named edge to the draft. Saving a version applies it. The Schema tab switches between Tables and History. The Awaiting approval banner shows the pending table count. Tables edits named routes through the shared canvas draft. Check supported saved versions on open and each minute while Schema is visible. Pause checks in the review modal and version previews. Refresh checks immediately. Check hourly edits the shared draft. Review changes opens a searchable DLS Modal with the selected table in its right aside, following the resource step in pipeline creation. Use compact canvas route rows with source, change summary and sink in the review list. Changes shows each column's current and proposed destination types with one inline action and a menu for alternatives. Full schema compares Source and Expected output including unchanged and audit fields. Keep decisions local until Save. Apply to draft when there are existing canvas edits. Closing the aside retains the decisions. Cancelling the modal discards them. History groups proposal transitions and configuration edits by table, event and outcome in a searchable feed. Keep distinct run timestamps separate. Its Run details filter loads revisions for a selected run. Reject closes an eligible proposal and keeps its table on hold. Tables allows reconsideration. Save sends the edited version ID for concurrency checks. Custom size edits a bounded column in the draft. Keep per-column decisions beside the comparison and reuse the pipeline Save and Undo actions. Expand a resource to compare source, destination and planned columns. History keeps the per-resource Altered count. Keep schema preparation outcomes distinct from data commit status. Run history shows a historical hold separately from the current decision. Only the live review queue indicates work still needed.

## Canvas

The pipeline's Canvas tab is two flat panes flush with the page. Nothing floats over the canvas, it shrinks instead.

```
PipelineCanvasPanelLayout          ResizablePanels hasDividers, storageKey filament:pipeline-canvas:sidebar
├─ main (fluid, min 240)
│  └─ PipelineCanvasPanelColumn    the run ids, Activity open or closed by the showActivity param
│     ├─ ResizablePanels VERTICAL hasDividers, storageKey filament:pipeline-canvas:activity
│     │  ├─ view (fluid, min 240)  PipelineCanvasFlow or PipelineCanvasRoutes
│     │  └─ Activity (open only)   header and feed, 320 by default, 160 to 640
│     └─ Activity header (collapsed only), under a Divider
└─ sidebar (showPanel only)        PipelineCanvasPanel, 420 by default, 320 to 760
```

- The sidebar shows Overview with nothing selected. Selecting a node or a connection shows its detail in place, with Back, Delete and Close in one header row. Selecting opens the sidebar, clicking empty canvas clears the selection. Open or closed is the `showPanel` search param.
- Every pane title row is `PipelineCanvasPanelHeader`, 41px tall. Extra controls go in `actions` before Delete and Close, and `hasDivider` draws the hairline under it.
- The open panel button is a `MEDIUM` `SECONDARY` icon button. On Canvas it sits top-right in the row of the view switcher, 16px in. On Routes it is the last toolbar item. It hides while the sidebar is open.
- The Routes toolbar never wraps. It measures its own width with `useElementWidth` and gives way in order. The sinks filter and then the search shrink to their minimums, Add route becomes a plus button, the view switcher drops its labels, and last the sinks filter hides. The toolbar clips its own content, so the frame before it measures never scrolls the pane. The breakpoints are named constants in `routes/constants.ts`.
- Route rows shrink their source and sink islands down to a minimum. The list scrolls sideways only below that floor, and only the list scrolls, never the toolbar or the page.
- Activity never opens by itself. Its header shows a square `PipelineRunStatusBeacon` and Running while a run is active. The whole header row is the toggle, a stretched button under the row the way a collapsible `Widget` header works, with the caret as a plain icon. The feed is mono `BODY_SM`, virtualized and follows new lines. Wheel up, ↑, PageUp, Home or grabbing the scrollbar unpins it, and within 24px of the bottom it follows again. While unpinned the visible lines stay put and new events only append.
- Open or closed is the `showActivity` search param, the same way `showPanel` drives the sidebar. Nothing but the header sets it, so a run never opens Activity. Sizes persist in the two storage keys, never in the URL.
- The panel chrome (open panel, Back, Delete, Close, the activity header) carries no tooltips, only `ariaLabel` ([product.md](./product.md#interaction-rules)).

## Modal

- Opened by `?flow=` and rendered by `FilamentLayout`. It stays mounted, takes `isOpen`, `onClose` and its record as props, and keys its provider with `useOverlaySession(isOpen)` so each open starts fresh while the exit still animates.
- `ModalSize.MEDIUM` for a form or a dialog. A chooser or a multi-step wizard is `isFullscreen` with a `header` title row ("New pipeline", "New source"), its navigation in `sidebar`, its actions in `footer` and `hasDividers`. The body is `isFlush` and each step owns its padding.
- Detail on one row of a fullscreen body opens in the Modal `aside`, a panel beside the dialog that gives the body room instead of covering it. Its root is a `Box` with a fixed `width` and `minWidth="100%"`, so it fills the row when the Modal stacks it under the dialog below 768px. Its title row is a `MEDIUM` `BaseHeader` padded 12 and 16 so it lines up with the dialog's title row, and anything that must stay in reach sits in a pinned footer under a `Divider`. The wizard drops its `sidebar` while the aside is open so the body keeps its width. The columns pane on the resources step is the reference (`CreatePipelineModalResourcesColumnsPane`). Content that can outgrow the dialog, such as an editor, sits in an absolutely positioned `Box` with a `minHeight` so the aside keeps the dialog's height and scrolls inside. Show what a draft changes with a ghost `CodeDiff` flush in the aside (`PipelineTransformFieldsStepYaml`), not a framed `CodeBlock`.
- The same shell shows every state. Error is an `ErrorLayout` with a Close button inside the body, loading is `PendingLayout`, loaded is the provider and the content.
- The footer is end-aligned, Back or Cancel `SECONDARY` first and the one `PRIMARY` action last. A pending action uses the button's `isLoading`.
- A wizard's sidebar is a DLS `Stepper` in the Modal `sidebar` slot, which draws the column, its fill and its hairline. While Next is disabled the footer shows a red "Invalid" `Chip` whose `tooltip` lists the blocking hints.

## Confirmation

- `useConfirm` (`hooks/useConfirm.ts`) holds the target, runs the mutation, toasts success and failure, closes, then calls `onConfirmed`.
- DLS `ConfirmDialog` with `isDestructive`, a question header ("Delete connection?"), a consequence description, a verb label and `confirmValue` for type-to-confirm. It consumes the promise `handleConfirm` returns, so there is no `isPending` plumbing. A caveat is an `Alert` passed as `children`.
- Gate a dialog on its host's `isOpen` too (`isOpen && confirmIsOpen`) so it closes with its drawer.
- Create forms and info dialogs are a plain `Modal`.

## State layouts

The three DLS state layouts fill their region. Each has its own size enum (`EmptyLayoutSize`, `ErrorLayoutSize`, `PendingLayoutSize`) exported from its module.

| | Use |
|---|---|
| `PendingLayout` | Whole-view loading. The route pending component, a drawer or modal body before its entity arrives, a form body before its schema arrives. |
| `EmptyLayout` | Nothing to show. `icon` for a plain state, `graphic` for a first-run illustration inside `components/EmptyGraphic`, a fixed 560 by 200 frame that fades and clips. The drawing fills the frame so every first-run page reads the same size. |
| `ErrorLayout` | Something failed, including not found. Always red. `detail={IS_DEBUG ? error.message : undefined}`. |

- Content-shaped loading is a DLS `Skeleton` in a sized `Box`, for table cells, KPI numbers and inline names.
- An error branch gets `ErrorLayout`, never an `EmptyLayout` with a red icon.
- Panel sections use the `SMALL` size with a header and description.

## Status marks

- **Category color comes from one registry map** of domain concept to `RoleColor` (transforms blue, schedules yellow). A new concept adds an entry there. A feature never picks a hue inline.

- **Every status mark is a square `Beacon`.** Pass `shape={BeaconShape.SQUARE}` on every `Beacon`. Filament has no round status dot. A plain DLS `Square` is a legend or series key, never a status.
- **Run status goes through `PipelineRunStatusBeacon`** (`components/runs/`). It draws a square `Beacon` from `PIPELINE_RUN_STATUS_TO_HUE_MAP[status]` (pass `failedResources` so a completed run with failures borrows the Partial label and hue, and `executionStatus` so an active continuous run shows its observed state, see `components/runs/utils.ts`). A Blocked run stays `RUNNING` on the server and reads as failing everywhere it shows, a `RoleColor | undefined` where `undefined` leaves the neutral fill. The same map feeds chart series colours, and run-status charts pass `swatch={ChartSwatch.SQUARE}` so legends match.
- **One map owns each status colour.** Run status lives in `components/runs/constants.ts`, beside `PIPELINE_RUN_STATUS_TO_LABEL_MAP`. Add a status there and nowhere else.
- **A mark pulses only while the thing is happening now.** `isPipelineRunStatusLive` (`components/runs/utils.ts`) decides for runs from `PIPELINE_RUN_LIVE_STATUSES` (Requested, Running) and `PIPELINE_EXECUTION_LIVE_OBSERVED_STATES` (Starting, Running, Draining, Retrying). Paused, Blocked, Scheduled and every finished status stay still. A webhook endpoint pulses only when Live. Pass `isStatic` on the swatch where it names a status as a category and shows no run, such as a filter option, a notifier event or a tile count.
- **A run status label stays neutral.** `PipelineRunStatus` composes the swatch with its own `Text`. A `Beacon` with a `label` colours the word and is for non-run state, such as the connection form's "Connected" or a webhook endpoint's "Live".
- **`Chip` is for small meta badges.** Status through `variant`, category through `color`. Pass `tooltip` on the Chip, never wrap it in `Tooltip`.
- Permission-gated actions are hidden or passed as `undefined`, not disabled. A page the viewer cannot use renders an `ErrorLayout` ("Admins only").

## Formatting and copy

DLS `utils/format` formats values and accepts `bigint` (`formatNumber`, `formatBytes`, `formatDuration`, `formatRelativeTime`, `formatDate`, `EMPTY_VALUE`). `utils/format.ts` keeps only Filament's rules, `formatTimestamp` (proto `0n` is `EMPTY_VALUE`) and `formatVersion`. Entity formatters live in the domain's `utils.ts` (`formatPipelineName`, `formatMemberName`). Counts with nouns go through `pluralize("sink", n, true)`.

The voice is plain and technical, with no exceptions ([product.md](./product.md#voice)). No "Oops", "Please", "successfully" or exclamation marks.

- Sentence case everywhere. Buttons are a verb or verb plus noun ("New pipeline", "Run now", "Delete connection"). Never "OK", "Submit", "Yes".
- Placeholders end with three dots ("Enter connection name...").
- Toasts. Success is one line, noun plus past tense ("Pipeline saved"). Error is "<Verb> failed" with `getErrorMessage(error, fallback)` as the description. Don't toast what the screen already shows.
- Confirm dialogs ask a question with the entity and describe the consequence.
- Empty states say "No <things> yet" or "No <things>" with a sentence that says what to do. A filtered empty result says "No <things> match your search".
- Inline validation is short and imperative with no period ("Name is required").
- Missing values are `EMPTY_VALUE`. Arrows in summaries are `→`.
- Ids, emails, numbers, commands and log lines are mono. Error text in tooltips is mono and selectable.
- **Times.** In tables, cards and banners a time is `formatRelativeTime` with `formatTimestamp` (local date, time and zone) in a `tooltip`. In drawers, `KeyValueList` rows and run info it is `formatTimestamp` alone.
- **Failures are stacked.** A plain one-line summary in `Text`, then the server's raw message in mono and selectable directly below, always visible. Never only "Run failed", never the raw message alone, never behind `IS_DEBUG`.
