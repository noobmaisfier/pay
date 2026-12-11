-- Identifiants UUID v7 (RFC 9562) : 48 bits de date en millisecondes + aléa.
-- Contrairement à l'UUID v4 (gen_random_uuid), ils sont triés par date de création : les insertions
-- tombent en fin d'index au lieu de se disperser (moins de fragmentation, meilleur cache), et
-- `ORDER BY id` suit l'ordre de création.
--
-- PostgreSQL 18+ fournit uuidv7() en natif : ce fichier ne fait alors RIEN.
-- PostgreSQL ≤ 17 : il crée une fonction uuidv7() équivalente (trié à la milliseconde ; au sein d'une
-- même milliseconde l'ordre n'est pas garanti, alors que la version native est monotone par session).
--
-- Côté Go, génère les ids que tu dois connaître AVANT l'insertion (ex. l'id d'un abonnement, qui entre dans
-- les références de facture) avec uuid.NewV7() (stdlib depuis Go 1.27, ou github.com/google/uuid ≥ 1.6).
-- qlx sait valider le format : `uuid7`.
DO $$
BEGIN
    IF to_regprocedure('uuidv7()') IS NULL THEN
        CREATE FUNCTION uuidv7() RETURNS uuid
        LANGUAGE sql VOLATILE PARALLEL SAFE AS $fn$
            -- part d'un UUID v4 aléatoire, écrase les 48 premiers bits par la date (ms),
            -- puis passe le nibble de version de 4 (0100) à 7 (0111) en levant les bits 52 et 53
            SELECT encode(
                set_bit(
                    set_bit(
                        overlay(uuid_send(gen_random_uuid())
                                PLACING substring(int8send((extract(epoch FROM clock_timestamp()) * 1000)::bigint) FROM 3)
                                FROM 1 FOR 6),
                        52, 1),
                    53, 1),
                'hex')::uuid
        $fn$;
    END IF;
END
$$;
