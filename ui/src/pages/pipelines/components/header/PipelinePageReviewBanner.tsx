import type { FC } from "react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Alert, { AlertVariant } from "@galaxy-io/dls/feedback/Alert";

import PipelinePageScheduleBanner from "@/pages/pipelines/components/header/PipelinePageScheduleBanner";
import { useSchemaReviewModal } from "@/pages/pipelines/schema/PipelineSchemaReviewProvider";

const PipelinePageReviewBanner: FC = () => {
  const review = useSchemaReviewModal();
  if (!review?.count) {
    return <PipelinePageScheduleBanner />;
  }

  return (
    <Alert
      isBanner
      variant={AlertVariant.WARNING}
      header="Awaiting approval"
      actions={
        <Button
          label="Review changes"
          size={ButtonSize.SMALL}
          variant={ButtonVariant.SECONDARY}
          onClick={() => review.open()}
        />
      }
    >
      {review.count === 1
        ? "1 table needs schema review."
        : `${review.count} tables need schema review.`}
    </Alert>
  );
};

export default PipelinePageReviewBanner;
