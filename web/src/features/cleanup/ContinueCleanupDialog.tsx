import { useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import {
  ChevronDown,
  Info,
  Network,
  RotateCcw,
  SkipForward,
} from "lucide-react";
import { previewSkipFailed } from "@/api/client";
import type {
  ActionAttempt,
  CleanupTask,
  SkipFailedPreview,
} from "@/api/types";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useLocale } from "@/i18n/LocaleProvider";
import {
  defaultExecutionConcurrency,
  ExecutionConcurrencyField,
  parseExecutionConcurrency,
} from "./ExecutionConcurrencyField";

interface ContinueCleanupProps {
  task: CleanupTask;
  scope: string;
  actions: ActionAttempt[];
  assetName: (id: string) => string;
  resourceLabel: (id: string) => ReactNode;
  progress: ReactNode;
  pending: boolean;
  error: unknown;
  onClose: () => void;
  onContinue: (options: {
    concurrency: number;
    skipPreview?: SkipFailedPreview;
  }) => void;
}

export function ContinueCleanupDialog({
  task,
  scope,
  actions,
  assetName,
  resourceLabel,
  progress,
  pending,
  error,
  onClose,
  onContinue,
}: ContinueCleanupProps) {
  const { t, formatError } = useLocale();
  const [skip, setSkip] = useState(false);
  const [limit, setLimit] = useState(defaultExecutionConcurrency);
  const concurrency = parseExecutionConcurrency(limit);
  const preview = useQuery({
    queryKey: ["cleanup-continue-preview", task.connection_id, task.id],
    queryFn: () => previewSkipFailed(task.connection_id, task.id),
    enabled: skip,
    retry: false,
    gcTime: 0,
    refetchOnWindowFocus: false,
  });
  const reviewed =
    skip && !preview.isFetching && !preview.isError ? preview.data : undefined;
  const failed = actions.filter((action) => action.status === "failed");
  const failedIDs =
    reviewed?.failed_asset_ids ?? failed.map((action) => action.asset_id);
  const name =
    failedIDs.length === 1
      ? assetName(failedIDs[0])
      : t("cleanup.failedCount", { count: failedIDs.length });
  const protectedResource =
    failed.length === 1 &&
    failedIDs.length === 1 &&
    failed[0].asset_id === failedIDs[0] &&
    (failed[0].provider_error?.category === "protected" ||
      failed[0].provider_error?.code === "EndpointProtected");
  const count = reviewed?.resumable_asset_ids.length ?? 0;
  const showModes = failed.length > 0 || skip;
  const retryDetail = protectedResource ? (
    <ContinuationWarning title={t("cleanup.retryProtected")}>
      {t("cleanup.retryResource", { name })}
    </ContinuationWarning>
  ) : (
    <p className="text-sm text-muted-foreground">
      {t("cleanup.continueDetail")}
    </p>
  );
  const enabled =
    !skip || (Boolean(reviewed?.version) && count > 0 && failedIDs.length > 0);
  const submit = () => {
    if (!enabled || pending || concurrency === null || (skip && !reviewed))
      return;
    onContinue({ concurrency, skipPreview: reviewed });
  };
  return (
    <AlertDialog open onOpenChange={(open) => !open && !pending && onClose()}>
      <AlertDialogContent className="max-h-[90dvh] min-w-0 grid-cols-[minmax(0,1fr)] overflow-y-auto p-4 sm:p-6">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <AlertDialogTitle>{t("cleanup.continueTitle")}</AlertDialogTitle>
          <AlertDialogDescription className="flex min-w-0 items-center gap-1.5 text-xs wrap-anywhere">
            <Network className="size-3.5 shrink-0" aria-hidden />
            {scope}
          </AlertDialogDescription>
        </div>
        {progress}
        {showModes ? (
          <Tabs
            value={skip ? "skip" : "retry"}
            onValueChange={(mode) => setSkip(mode === "skip")}
            className="min-w-0 gap-4"
          >
            <TabsList
              aria-label={t("cleanup.failureHandling")}
              className="h-10 w-full"
            >
              <TabsTrigger
                value="retry"
                disabled={pending}
                className="px-1 max-sm:text-xs"
              >
                <RotateCcw aria-hidden />
                {t("cleanup.retryFailed")}
              </TabsTrigger>
              <TabsTrigger
                value="skip"
                disabled={pending}
                className="px-1 max-sm:text-xs"
              >
                <SkipForward aria-hidden />
                {t("cleanup.skipFailed")}
              </TabsTrigger>
            </TabsList>
            <TabsContent value="retry">{retryDetail}</TabsContent>
            <TabsContent
              value="skip"
              aria-live="polite"
              className="min-w-0 text-sm wrap-anywhere"
            >
              {reviewed ? (
                <>
                  {enabled ? (
                    <p>{t("cleanup.skipSummary", { name })}</p>
                  ) : (
                    <ContinuationWarning title={t("cleanup.skipNone")}>
                      {!reviewed.blocked_asset_ids.length
                        ? t("cleanup.skipEmpty")
                        : protectedResource
                          ? t("cleanup.skipProtected", { name })
                          : t("cleanup.skipBlocked")}
                    </ContinuationWarning>
                  )}
                  {failedIDs.length > 1 && (
                    <ResourceGroup
                      title={t("cleanup.skipFailed")}
                      ids={failedIDs}
                      label={resourceLabel}
                    />
                  )}
                  <ResourceGroup
                    title={t("cleanup.continueResources")}
                    ids={reviewed.resumable_asset_ids}
                    label={resourceLabel}
                  />
                  <ResourceGroup
                    title={t(
                      enabled
                        ? "cleanup.blockedResources"
                        : "cleanup.reviewBlocked",
                    )}
                    ids={reviewed.blocked_asset_ids}
                    label={resourceLabel}
                  />
                </>
              ) : preview.isError ? (
                <div role="alert" className="space-y-2">
                  <p className="text-destructive">
                    {formatError(preview.error)}
                  </p>
                  <Button
                    variant="outline"
                    size="sm"
                    onClick={() => void preview.refetch()}
                  >
                    {t("cleanup.reloadPreview")}
                  </Button>
                </div>
              ) : (
                <p className="text-muted-foreground">{t("common.loading")}</p>
              )}
            </TabsContent>
          </Tabs>
        ) : (
          retryDetail
        )}
        {enabled && (
          <ExecutionConcurrencyField
            id="continue-execution-concurrency"
            value={limit}
            onChange={setLimit}
            compact
          />
        )}
        {error != null && (
          <p role="alert" className="text-sm wrap-anywhere text-destructive">
            {formatError(error)}
          </p>
        )}
        <AlertDialogFooter className="flex-row flex-wrap justify-end">
          <AlertDialogCancel disabled={pending}>
            {t("common.cancel")}
          </AlertDialogCancel>
          <Button
            disabled={pending || !enabled || concurrency === null}
            onClick={submit}
          >
            {pending
              ? t("cleanup.continuing")
              : !skip
                ? t(showModes ? "cleanup.retryAndContinue" : "cleanup.continue")
                : enabled
                  ? t("cleanup.continueCount", { count })
                  : t("cleanup.skipAndContinue")}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}

function ContinuationWarning({
  title,
  children,
}: {
  title: string;
  children: ReactNode;
}) {
  return (
    <Alert className="border-warning/30 bg-warning/10 text-warning-foreground">
      <Info aria-hidden />
      <AlertTitle className="line-clamp-none">{title}</AlertTitle>
      <AlertDescription className="text-xs leading-5 wrap-anywhere text-inherit">
        {children}
      </AlertDescription>
    </Alert>
  );
}

function ResourceGroup({
  title,
  ids,
  label,
}: {
  title: string;
  ids: string[];
  label: (id: string) => ReactNode;
}) {
  const { t } = useLocale();
  const [expanded, setExpanded] = useState(false);
  if (!ids.length) return null;
  return (
    <details
      className="group/resources border-b"
      onToggle={(event) => setExpanded(event.currentTarget.open)}
    >
      <summary className="flex min-h-11 cursor-pointer list-none items-center gap-2 text-sm font-medium [&::-webkit-details-marker]:hidden">
        {title}
        <span className="ml-auto shrink-0 font-normal text-muted-foreground">
          {t("cleanup.resourceCount", { count: ids.length })}
        </span>
        <ChevronDown
          className="size-4 shrink-0 group-open/resources:rotate-180"
          aria-hidden
        />
      </summary>
      {expanded && (
        <ul className="max-h-44 space-y-2 overflow-auto pb-3 text-xs leading-5 text-muted-foreground">
          {ids.map((id) => (
            <li key={id}>{label(id)}</li>
          ))}
        </ul>
      )}
    </details>
  );
}
