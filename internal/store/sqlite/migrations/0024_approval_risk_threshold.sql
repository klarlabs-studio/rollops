ALTER TABLE target_bindings ADD COLUMN approval_risk_threshold REAL NOT NULL DEFAULT 0
    CHECK (approval_risk_threshold BETWEEN 0 AND 1);
