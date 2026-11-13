from flask import Flask
import flask_restful
from flask_restful import Resource, Api, request
from flask_httpauth import HTTPTokenAuth
from flask import send_from_directory  
import os
import sys
from functools import wraps

app = Flask(__name__)
# auth = HTTPTokenAuth(scheme='Token')
api = Api(app)

tokens = {
    "secret-token-1": "john",
    "secret-token-2": "susan"
}


def token(func):
    sys.stderr.write(request.headers) 
    return func()

def authenticate(func):
    @wraps(func)
    def wrapper(*args, **kwargs):
        sys.stderr.write(str(request.headers))
        if 'authorization' in request.headers :
            sys.stderr.write('Auth header\n')

            path_variables = kwargs

            user = { 
                    'id' : 'mgu123' ,
                    'role' : 'admin' ,
                    'has_access' : True
                    }
         
            return func(*args, **kwargs , user=user  )
            # h = request.args 
            # sys.stderr.write(str(h))
            # sys.stderr.write(str(request.headers))
      

        # if acct:
        #     return func(*args, **kwargs)

        else :
            sys.stderr.write('NO HEADER\n')
            return func(*args, **kwargs)


        # flask_restful.abort(401)
    return wrapper


class Resource(flask_restful.Resource):
    method_decorators = [authenticate]


class Base(Resource):
    def get(self):
        return {'info': 'Location API' , 'resources': [ 'location' ]}


class Locations(Resource) :
    import yaml
    import locations

    def get(self,  user=None  , **kwargs  ):

        return { 
            'location' : None , 
            'lib' : os.environ.get('PYTHONPATH'),
            'path' : os.environ.get('HOME'),
            'args' : kwargs ,
            'query' : request.args , # kwargs.get('node_id' , False) ,
            'user' : user ,
            
            # 'auth' : str(auth)  
            }

api.add_resource(Base, '/')

api.add_resource(Locations, "/locations/<node_id>")

@app.route('/locations')
def location_info() :
    location = Locations()
    sys.stderr.write(str(location))
    return location.get()

@app.route('/favicon.ico') 
def favicon(): 
    return None
    # return send_from_directory(os.path.join(app.root_path, 'static'), 'favicon.ico', mimetype='image/vndm.icrosoft.icon'

if __name__ == '__main__':
    app.run(debug=True)