package fault

import (
	"fmt"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// reservedWords is the list of DynamoDB reserved words. An attribute name in
// this list must be written through an ExpressionAttributeNames placeholder.
var reservedWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`ABORT ABSOLUTE ACTION ADD AFTER AGENT AGGREGATE ALL ALLOCATE ALTER ANALYZE AND ANY ARCHIVE ARE ARRAY AS ASC ASCII
ASENSITIVE ASSERTION ASYMMETRIC AT ATOMIC ATTACH ATTRIBUTE AUTH AUTHORIZATION AUTHORIZE AUTO AVG BACK BACKUP BASE BATCH BEFORE BEGIN
BETWEEN BIGINT BINARY BIT BLOB BLOCK BOOLEAN BOTH BREADTH BUCKET BULK BY BYTE CALL CALLED CALLING CAPACITY CASCADE CASCADED CASE CAST
CATALOG CHAR CHARACTER CHECK CLASS CLOB CLOSE CLUSTER CLUSTERED CLUSTERING CLUSTERS COALESCE COLLATE COLLATION COLLECTION COLUMN
COLUMNS COMBINE COMMENT COMMIT COMPACT COMPILE COMPRESS CONDITION CONFLICT CONNECT CONNECTION CONSISTENCY CONSISTENT CONSTRAINT
CONSTRAINTS CONSTRUCTOR CONSUMED CONTINUE CONVERT COPY CORRESPONDING COUNT COUNTER CREATE CROSS CUBE CURRENT CURSOR CYCLE DATA DATABASE
DATE DATETIME DAY DEALLOCATE DEC DECIMAL DECLARE DEFAULT DEFERRABLE DEFERRED DEFINE DEFINED DEFINITION DELETE DELIMITED DEPTH DEREF DESC
DESCRIBE DESCRIPTOR DETACH DETERMINISTIC DIAGNOSTICS DIRECTORIES DISABLE DISCONNECT DISTINCT DISTRIBUTE DO DOMAIN DOUBLE DROP DUMP
DURATION DYNAMIC EACH ELEMENT ELSE ELSEIF EMPTY ENABLE END EQUAL EQUALS ERROR ESCAPE ESCAPED EVAL EVALUATE EXCEEDED EXCEPT EXCEPTION
EXCEPTIONS EXCLUSIVE EXEC EXECUTE EXISTS EXIT EXPLAIN EXPLODE EXPORT EXPRESSION EXTENDED EXTERNAL EXTRACT FAIL FALSE FAMILY FETCH FIELDS
FILE FILTER FILTERING FINAL FINISH FIRST FIXED FLATTERN FLOAT FOR FORCE FOREIGN FORMAT FORWARD FOUND FREE FROM FULL FUNCTION FUNCTIONS
GENERAL GENERATE GET GLOB GLOBAL GO GOTO GRANT GREATER GROUP GROUPING HANDLER HASH HAVE HAVING HEAP HIDDEN HOLD HOUR IDENTIFIED IDENTITY
IF IGNORE IMMEDIATE IMPORT IN INCLUDING INCLUSIVE INCREMENT INCREMENTAL INDEX INDEXED INDEXES INDICATOR INFINITE INITIALLY INLINE INNER
INNTER INOUT INPUT INSENSITIVE INSERT INSTEAD INT INTEGER INTERSECT INTERVAL INTO INVALIDATE IS ISOLATION ITEM ITEMS ITERATE JOIN KEY
KEYS LAG LANGUAGE LARGE LAST LATERAL LEAD LEADING LEAVE LEFT LENGTH LESS LEVEL LIKE LIMIT LIMITED LINES LIST LOAD LOCAL LOCALTIME
LOCALTIMESTAMP LOCATION LOCATOR LOCK LOCKS LOG LOGED LONG LOOP LOWER MAP MATCH MATERIALIZED MAX MAXLEN MEMBER MERGE METHOD METRICS MIN
MINUS MINUTE MISSING MOD MODE MODIFIES MODIFY MODULE MONTH MULTI MULTISET NAME NAMES NATIONAL NATURAL NCHAR NCLOB NEW NEXT NO NONE NOT
NULL NULLIF NUMBER NUMERIC OBJECT OF OFFLINE OFFSET OLD ON ONLINE ONLY OPAQUE OPEN OPERATOR OPTION OR ORDER ORDINALITY OTHER OTHERS OUT
OUTER OUTPUT OVER OVERLAPS OVERRIDE OWNER PAD PARALLEL PARAMETER PARAMETERS PARTIAL PARTITION PARTITIONED PARTITIONS PATH PERCENT
PERCENTILE PERMISSION PERMISSIONS PIPE PIPELINED PLAN POOL POSITION PRECISION PREPARE PRESERVE PRIMARY PRIOR PRIVATE PRIVILEGES
PROCEDURE PROCESSED PROJECT PROJECTION PROPERTY PROVISIONING PUBLIC PUT QUERY QUIT QUORUM RAISE RANDOM RANGE RANK RAW READ READS REAL
REBUILD RECORD RECURSIVE REDUCE REF REFERENCE REFERENCES REFERENCING REGEXP REGION REINDEX RELATIVE RELEASE REMAINDER RENAME REPEAT
REPLACE REQUEST RESET RESIGNAL RESOURCE RESPONSE RESTORE RESTRICT RESULT RETURN RETURNING RETURNS REVERSE REVOKE RIGHT ROLE ROLES
ROLLBACK ROLLUP ROUTINE ROW ROWS RULE RULES SAMPLE SATISFIES SAVE SAVEPOINT SCAN SCHEMA SCOPE SCROLL SEARCH SECOND SECTION SEGMENT
SEGMENTS SELECT SELF SEMI SENSITIVE SEPARATE SEQUENCE SERIALIZABLE SESSION SET SETS SHARD SHARE SHARED SHORT SHOW SIGNAL SIMILAR SIZE
SKEWED SMALLINT SNAPSHOT SOME SOURCE SPACE SPACES SPARSE SPECIFIC SPECIFICTYPE SPLIT SQL SQLCODE SQLERROR SQLEXCEPTION SQLSTATE
SQLWARNING START STATE STATIC STATUS STORAGE STORE STORED STREAM STRING STRUCT STYLE SUB SUBMULTISET SUBPARTITION SUBSTRING SUBTYPE SUM
SUPER SYMMETRIC SYNONYM SYSTEM TABLE TABLESAMPLE TEMP TEMPORARY TERMINATED TEXT THAN THEN THROUGHPUT TIME TIMESTAMP TIMEZONE TINYINT TO
TOKEN TOTAL TOUCH TRAILING TRANSACTION TRANSFORM TRANSLATE TRANSLATION TREAT TRIGGER TRIM TRUE TRUNCATE TTL TUPLE TYPE UNDER UNDO UNION
UNIQUE UNIT UNKNOWN UNLOGGED UNNEST UNPROCESSED UNSIGNED UNTIL UPDATE UPPER URL USAGE USE USER USERS USING UUID VACUUM VALUE VALUED
VALUES VARCHAR VARIABLE VARIANCE VARINT VARYING VIEW VIEWS VIRTUAL VOID WAIT WHEN WHENEVER WHERE WHILE WINDOW WITH WITHIN WITHOUT WORK
WRAPPED WRITE YEAR ZONE`) {
		m[w] = true
	}
	return m
}()

func isReserved(name string) bool { return reservedWords[strings.ToUpper(name)] }

// checkPlaceholders mirrors DynamoDB's up-front validation: every #name and
// :value used by the expressions must be defined, and every one defined must be
// used by at least one expression of the call.
func checkPlaceholders(names map[string]string, values attrs, exprs ...string) error {
	usedN, usedV := map[string]bool{}, map[string]bool{}
	for _, e := range exprs {
		toks, err := tokenize(e)
		if err != nil {
			return err
		}
		for _, t := range toks {
			switch {
			case strings.HasPrefix(t, "#"):
				usedN[t] = true
				if _, ok := names[t]; !ok {
					return validation("an expression attribute name used in the document path is not defined; attribute name: %s", t)
				}
			case strings.HasPrefix(t, ":"):
				usedV[t] = true
				if _, ok := values[t]; !ok {
					return validation("an expression attribute value used in expression is not defined; attribute value: %s", t)
				}
			}
		}
	}
	for k := range names {
		if !usedN[k] {
			return validation("value provided in ExpressionAttributeNames unused in expressions: keys: {%s}", k)
		}
	}
	for k := range values {
		if !usedV[k] {
			return validation("value provided in ExpressionAttributeValues unused in expressions: keys: {%s}", k)
		}
	}
	return nil
}

// refersToKey reports whether an expression mentions the PK or SK attributes.
func refersToKey(expr string, names map[string]string) bool {
	toks, _ := tokenize(expr)
	for _, t := range toks {
		if strings.HasPrefix(t, "#") {
			t = names[t]
		}
		if t == "PK" || t == "SK" {
			return true
		}
	}
	return false
}

// checkKeyCondition requires "PK = :v" plus at most one SK clause (=, <, <=, >,
// >=, BETWEEN, begins_with), in either order, as DynamoDB does.
func checkKeyCondition(src string, names map[string]string) error {
	toks, err := tokenize(src)
	if err != nil {
		return err
	}
	bad := func() error {
		return validation("invalid KeyConditionExpression: need an equality condition on PK and at most one condition on SK")
	}
	if len(toks) == 0 {
		return bad()
	}
	attr := func(t string) string {
		if strings.HasPrefix(t, "#") {
			return names[t]
		}
		return t
	}
	i := 0
	peekN := func(n int) string {
		if i+n < len(toks) {
			return toks[i+n]
		}
		return ""
	}
	isVal := func(t string) bool { return strings.HasPrefix(t, ":") }
	var pkEq, skClauses int
	for {
		switch {
		case strings.EqualFold(peekN(0), "begins_with") && peekN(1) == "(" && peekN(3) == "," && isVal(peekN(4)) && peekN(5) == ")":
			if attr(peekN(2)) != "SK" {
				return bad()
			}
			skClauses++
			i += 6
		case isVal(peekN(0)) && peekN(1) == "=" && attr(peekN(2)) == "PK",
			attr(peekN(0)) == "PK" && peekN(1) == "=" && isVal(peekN(2)):
			pkEq++
			i += 3
		case attr(peekN(0)) == "SK" && strings.EqualFold(peekN(1), "BETWEEN") && isVal(peekN(2)) && strings.EqualFold(peekN(3), "AND") && isVal(peekN(4)):
			skClauses++
			i += 5
		case attr(peekN(0)) == "SK" && strings.Contains("= < <= > >=", peekN(1)) && peekN(1) != "" && isVal(peekN(2)):
			skClauses++
			i += 3
		default:
			return bad()
		}
		if i == len(toks) {
			break
		}
		if !strings.EqualFold(toks[i], "AND") {
			return bad()
		}
		i++
	}
	if pkEq != 1 || skClauses > 1 {
		return bad()
	}
	return nil
}

// canon is a canonical, type-tagged rendering of a value, for fingerprints.
func canon(v types.AttributeValue) string {
	switch x := v.(type) {
	case *types.AttributeValueMemberS:
		return fmt.Sprintf("S(%q)", x.Value)
	case *types.AttributeValueMemberN:
		if r, ok := rat(x); ok {
			return "N(" + r.RatString() + ")"
		}
		return "N(" + x.Value + ")"
	case *types.AttributeValueMemberB:
		return fmt.Sprintf("B(%x)", x.Value)
	case *types.AttributeValueMemberBOOL:
		return fmt.Sprintf("BOOL(%t)", x.Value)
	case *types.AttributeValueMemberNULL:
		return "NULL"
	case *types.AttributeValueMemberL:
		parts := make([]string, len(x.Value))
		for i, e := range x.Value {
			parts[i] = canon(e)
		}
		return "L[" + strings.Join(parts, ",") + "]"
	case *types.AttributeValueMemberM:
		return "M" + canonItem(x.Value)
	case *types.AttributeValueMemberSS, *types.AttributeValueMemberNS, *types.AttributeValueMemberBS:
		return fmt.Sprintf("%T%v", v, setKeys(v))
	}
	return fmt.Sprintf("%T", v)
}

func canonItem(it attrs) string {
	keys := make([]string, 0, len(it))
	for k := range it {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%q:%s", k, canon(it[k]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func canonNames(n map[string]string) string {
	keys := make([]string, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + n[k]
	}
	return strings.Join(parts, ",")
}

// setKeys returns the sorted, de-duplicated canonical elements of a set value.
func setKeys(v types.AttributeValue) []string {
	var out []string
	switch x := v.(type) {
	case *types.AttributeValueMemberSS:
		out = append(out, x.Value...)
	case *types.AttributeValueMemberNS:
		for _, n := range x.Value {
			if r, ok := rat(&types.AttributeValueMemberN{Value: n}); ok {
				out = append(out, r.RatString())
			} else {
				out = append(out, n)
			}
		}
	case *types.AttributeValueMemberBS:
		for _, b := range x.Value {
			out = append(out, string(b))
		}
	}
	sort.Strings(out)
	uniq := out[:0]
	for i, s := range out {
		if i == 0 || s != out[i-1] {
			uniq = append(uniq, s)
		}
	}
	return uniq
}

// elementKey is the setKeys form of one element, or false if v is not a scalar of a set type.
func elementKey(setType, v types.AttributeValue) (string, bool) {
	switch setType.(type) {
	case *types.AttributeValueMemberSS:
		if s, ok := v.(*types.AttributeValueMemberS); ok {
			return s.Value, true
		}
	case *types.AttributeValueMemberNS:
		if r, ok := rat(v); ok {
			return r.RatString(), true
		}
	case *types.AttributeValueMemberBS:
		if b, ok := v.(*types.AttributeValueMemberB); ok {
			return string(b.Value), true
		}
	}
	return "", false
}
