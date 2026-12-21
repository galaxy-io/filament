BEGIN;
CREATE SCHEMA demo;
CREATE TABLE demo.version (version integer PRIMARY KEY);
INSERT INTO demo.version VALUES (1);

CREATE TABLE public.orders (
    id integer PRIMARY KEY,
    customer varchar(12) NOT NULL,
    amount numeric(8,2) NOT NULL,
    promo varchar(6)
);
INSERT INTO public.orders VALUES
    (1, 'Northstar', 149.95, 'SAVE10'),
    (2, 'Bluebird', 38.50, NULL),
    (3, 'Juniper', 207.00, 'BUNDLE');

CREATE TABLE public.invoices (
    id integer PRIMARY KEY,
    order_id integer NOT NULL,
    issued date NOT NULL
);
INSERT INTO public.invoices VALUES
    (101, 1, '2026-01-03'),
    (102, 2, '2026-01-05');
COMMIT;
