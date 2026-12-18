-- +goose Up
ALTER TABLE gate_results ADD COLUMN failure_class text
    CONSTRAINT gate_results_failure_class_check CHECK (failure_class IN ('configuration'));
