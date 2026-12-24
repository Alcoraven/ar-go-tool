CREATE TABLE atm_task_config (
    task_id       BIGINT NOT NULL,
    group_id      BIGINT NOT NULL DEFAULT 0,
    enabled       TINYINT NOT NULL DEFAULT 0,
    auto_create   TINYINT NOT NULL DEFAULT 0,
    start_minute  INT NOT NULL DEFAULT 0,
    sort          INT NOT NULL DEFAULT 10,
    instance_ids  TEXT NOT NULL,
    dependencies  TEXT NOT NULL,
    PRIMARY KEY (task_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci;

CREATE TABLE atm_batch (
    id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    batch_id       VARCHAR(64) NOT NULL,
    name           VARCHAR(255) NOT NULL,
    creator_id     BIGINT NOT NULL DEFAULT 0,
    creator_name   VARCHAR(100) NOT NULL DEFAULT '',
    priority       INT NOT NULL,
    mode           TINYINT NOT NULL,
    status         TINYINT NOT NULL DEFAULT 0,
    task_count     INT NOT NULL,
    success_count  INT NOT NULL DEFAULT 0,
    created_at     BIGINT NOT NULL,
    started_at     BIGINT NOT NULL DEFAULT 0,
    finished_at    BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (id),
    UNIQUE KEY uk_batch_id (batch_id),
    KEY idx_created_at (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci;

CREATE TABLE atm_batch_task (
    id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    batch_id         VARCHAR(64) NOT NULL,
    task_id          BIGINT NOT NULL,
    task_date        CHAR(10) NOT NULL,
    priority         INT NOT NULL,
    sort             INT NOT NULL DEFAULT 10,
    executable_at    BIGINT NOT NULL,
    instance_ids     TEXT NOT NULL,
    run_instance_id  INT NOT NULL DEFAULT 0,
    started_at       BIGINT NOT NULL DEFAULT 0,
    finished_at      BIGINT NOT NULL DEFAULT 0,
    status           TINYINT NOT NULL DEFAULT 0,
    detail           TEXT NOT NULL,
    PRIMARY KEY (id),
    KEY idx_schedule (status, priority, task_date, sort, task_id, id),
    KEY idx_dependency (task_id, task_date, status),
    KEY idx_task_date (task_date),
    KEY idx_batch_status (batch_id, status),
    KEY idx_instance_status (run_instance_id, status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci;
