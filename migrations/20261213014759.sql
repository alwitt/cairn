-- Modify "artifacts" table
ALTER TABLE "public"."artifacts" DROP COLUMN "object_key", DROP COLUMN "mime_type", DROP COLUMN "size", DROP COLUMN "state", ADD COLUMN "current_version_id" text NULL, ADD COLUMN "max_versions" bigint NULL;
-- Create index "idx_artifacts_current_version_id" to table: "artifacts"
CREATE INDEX "idx_artifacts_current_version_id" ON "public"."artifacts" ("current_version_id");
-- Create "artifact_versions" table
CREATE TABLE "public"."artifact_versions" (
  "id" text NOT NULL,
  "artifact_id" text NOT NULL,
  "object_id" text NULL,
  "created_at" timestamptz NULL,
  "updated_at" timestamptz NULL,
  PRIMARY KEY ("id")
);
-- Create index "idx_artifact_versions_artifact_id" to table: "artifact_versions"
CREATE INDEX "idx_artifact_versions_artifact_id" ON "public"."artifact_versions" ("artifact_id");
-- Create index "idx_artifact_versions_object_id" to table: "artifact_versions"
CREATE INDEX "idx_artifact_versions_object_id" ON "public"."artifact_versions" ("object_id");
-- Create "storage_objects" table
CREATE TABLE "public"."storage_objects" (
  "id" text NOT NULL,
  "object_key" text NOT NULL,
  "size" bigint NOT NULL,
  "mime_type" text NOT NULL,
  "checksum" text NOT NULL,
  "created_at" timestamptz NULL,
  "updated_at" timestamptz NULL,
  PRIMARY KEY ("id")
);
-- Create index "idx_storage_objects_checksum" to table: "storage_objects"
CREATE UNIQUE INDEX "idx_storage_objects_checksum" ON "public"."storage_objects" ("checksum");
-- Create index "idx_storage_objects_object_key" to table: "storage_objects"
CREATE UNIQUE INDEX "idx_storage_objects_object_key" ON "public"."storage_objects" ("object_key");
-- Modify "artifacts" table
ALTER TABLE "public"."artifacts" ADD CONSTRAINT "fk_artifacts_current_version" FOREIGN KEY ("current_version_id") REFERENCES "public"."artifact_versions" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION;
-- Modify "artifact_versions" table
ALTER TABLE "public"."artifact_versions" ADD CONSTRAINT "fk_artifact_versions_artifact" FOREIGN KEY ("artifact_id") REFERENCES "public"."artifacts" ("id") ON UPDATE NO ACTION ON DELETE CASCADE, ADD CONSTRAINT "fk_artifact_versions_object" FOREIGN KEY ("object_id") REFERENCES "public"."storage_objects" ("id") ON UPDATE NO ACTION ON DELETE SET NULL;
