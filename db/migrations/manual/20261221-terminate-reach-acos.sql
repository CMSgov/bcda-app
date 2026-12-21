UPDATE
    acos
SET
    -- overwrite termination details with cutoffdate of "July 30, 2027", denylisttype of "involuntary", and terminationdate of "December 31, 2026"
    termination_details = '{"CutoffDate": "2027-07-30T23:59:59Z", "DenylistType": 0, "TerminationDate": "2026-12-31T23:59:59Z"}' :: jsonb
WHERE
    cms_id ~ '^D\d{4}$' -- only for reach acos D####
    AND (
        termination_details ->> 'CutoffDate' IS NULL -- for acos that have not already been cut off
        OR (termination_details ->> 'CutoffDate') :: timestamptz > '2027-07-30T23:59:59Z' :: timestamptz -- or for acos who will be cut off later than the new date
    );