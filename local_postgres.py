"""The local Beacon fixture's parameterized PostgreSQL connection."""

import ctypes as ct
import ctypes.util
from contextlib import contextmanager


class DatabaseError(RuntimeError):
    pass


class Postgres:
    def __init__(self, dsn, library_path=None):
        self.dsn = dsn.encode()
        self.library = ct.CDLL(library_path or ctypes.util.find_library("pq") or "libpq.so.5")
        pointer = ct.c_void_p
        string = ct.c_char_p
        integer = ct.c_int
        signatures = {
            "PQconnectdb": (pointer, [string]),
            "PQstatus": (integer, [pointer]),
            "PQerrorMessage": (string, [pointer]),
            "PQfinish": (None, [pointer]),
            "PQexec": (pointer, [pointer, string]),
            "PQexecParams": (pointer, [pointer, string, integer, pointer, ct.POINTER(string), pointer, pointer, integer]),
            "PQresultStatus": (integer, [pointer]),
            "PQresultErrorMessage": (string, [pointer]),
            "PQntuples": (integer, [pointer]),
            "PQnfields": (integer, [pointer]),
            "PQfname": (string, [pointer, integer]),
            "PQgetisnull": (integer, [pointer, integer, integer]),
            "PQgetvalue": (string, [pointer, integer, integer]),
            "PQclear": (None, [pointer]),
        }
        for name, (result, args) in signatures.items():
            function = getattr(self.library, name)
            function.restype = result
            function.argtypes = args

    @contextmanager
    def transaction(self, *, read_only=False):
        connection = self.library.PQconnectdb(self.dsn)
        if not connection:
            raise DatabaseError("libpq could not allocate a connection")
        try:
            if self.library.PQstatus(connection) != 0:
                raise DatabaseError(self.library.PQerrorMessage(connection).decode())
            self.execute(connection, "BEGIN READ ONLY" if read_only else "BEGIN")
            yield lambda query, *params: self.execute(connection, query, *params)
            self.execute(connection, "COMMIT")
        finally:
            # Closing the connection also rolls back any uncommitted transaction.
            self.library.PQfinish(connection)

    def execute(self, connection, query, *params):
        lib = self.library
        if params:
            values = (ct.c_char_p * len(params))(*(
                None if value is None else str(value).encode() for value in params
            ))
            result = lib.PQexecParams(connection, query.encode(), len(params), None, values, None, None, 0)
        else:
            result = lib.PQexec(connection, query.encode())
        if not result:
            raise DatabaseError(lib.PQerrorMessage(connection).decode())
        try:
            status = lib.PQresultStatus(result)
            if status == 1:  # PGRES_COMMAND_OK
                return []
            if status != 2:  # PGRES_TUPLES_OK
                raise DatabaseError(lib.PQresultErrorMessage(result).decode())
            fields = [lib.PQfname(result, i).decode() for i in range(lib.PQnfields(result))]
            return [
                {
                    name: None if lib.PQgetisnull(result, row, col) else lib.PQgetvalue(result, row, col).decode()
                    for col, name in enumerate(fields)
                }
                for row in range(lib.PQntuples(result))
            ]
        finally:
            lib.PQclear(result)
