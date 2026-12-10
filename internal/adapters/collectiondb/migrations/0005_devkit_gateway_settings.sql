CREATE TABLE ai_devkit_gateway_settings (
    id integer PRIMARY KEY CHECK (id = 1),
    request_limit integer NOT NULL CHECK (request_limit >= 0)
);

INSERT INTO ai_devkit_gateway_settings (id, request_limit) VALUES (1, 20);
