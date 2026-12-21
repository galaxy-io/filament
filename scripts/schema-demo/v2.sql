BEGIN;
LOCK TABLE demo.version IN EXCLUSIVE MODE;
SELECT version = 1 AS upgrade FROM demo.version \gset
\if :upgrade
ALTER TABLE public.orders
    ALTER COLUMN customer TYPE varchar(64),
    ALTER COLUMN amount TYPE numeric(14,4),
    ALTER COLUMN promo TYPE text,
    ADD COLUMN region text;
UPDATE public.orders SET region = 'West' WHERE id = 1;

-- Unbounded text still fits the existing six-character destination via conformance.
INSERT INTO public.orders VALUES
    (4, 'Silver Birch Trading', 1234567.8912, 'WINTER25', 'East'),
    (5, 'High Meadow Supply', 450.1250, 'SPRINGSALE', 'West');

CREATE TABLE public.orders_eu (LIKE public.orders INCLUDING ALL);
INSERT INTO public.orders_eu VALUES
    (6, 'Alpine Coffee', 129.7500, 'COFFEE', 'Europe');

CREATE TABLE public.invoices_eu (LIKE public.invoices INCLUDING ALL);
INSERT INTO public.invoices_eu VALUES (103, 6, '2026-02-02');
UPDATE demo.version SET version = 2;
\else
\echo Already at version 2.
\endif
COMMIT;
